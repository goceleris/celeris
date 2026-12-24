package swclose1766test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// celeris#1766, stage A+ and B: two more Close-before-WriteHeader shapes.
// Stage A+ logged the wire; stage B asserts it (the rulings of celeris#1766),
// except for the detached HTTP/1 connection of the native engines, which is held
// (ruling R5) and stays a probe that logs:
//
//   - TestStreamWriterDetached1766: the handler takes the StreamWriter, calls
//     Context.Detach, and a goroutine calls Close before any WriteHeader (or does
//     not: the control) and then done(). "after": the goroutine is released after
//     the handler returned (a channel closed by the handler's defer, then 20 ms),
//     which is the shape the coordinator asked for; on HTTP/2 the stream has ended
//     with the handler by then, so the goroutine's calls are refused. "joined": the
//     handler waits for the goroutine, done() included, before it returns (the way
//     the docs ask for HTTP/2).
//   - TestStreamWriterErrorReturn1766: the handler takes the StreamWriter, calls
//     Close before any WriteHeader (or does not: the control) and returns an error:
//     a plain one, or celeris.NewHTTPError(500, "http boom").
//
// Names: TestStreamWriter...1766/<engine>/<h1|h2>/<cell>, so the allow-list regex
// TestStreamWriter[A-Za-z]+1766/(io_uring|adaptive) covers their skips too.

func register1766b(s *celeris.Server, rec *rec1766) {
	register1766(s, rec)
	s.GET("/det/:kind/:variant", detHandler1766(rec)).Async()
	s.GET("/err/:mode/:kind", errHandler1766(rec)).Async()
	s.GET("/fl/:kind", flushHandler1766(rec)).Async()
	s.GET("/bare/:mode", bareHandler1766(rec)).Async()
	s.HEAD("/bare/:mode", bareHandler1766(rec)).Async()
	s.HEAD("/det/:kind/:variant", detHandler1766(rec)).Async()
	s.GET("/whole/:kind", wholeHandler1766(rec)).Async()
	s.GET("/dtake", detTakeHandler1766(rec)).Async()
	s.GET("/cmp/:kind", cmpHandler1766(rec)).Async()
	s.HEAD("/cmp/:kind", cmpHandler1766(rec)).Async()
}

// flushHandler1766: a writer taken and used only in ways that put nothing on the
// wire (a Flush), then the handler returns, with no error ("flush") or with one
// ("flusherr"; the documented rule is that once the writer was used the error is
// not written: the response is the empty 200).
func flushHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1766
		defer func() { rec.results <- res }()
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return nil
		}
		if c.Param("kind") == "close" { // nothing sent: a Close before any use
			res.calls = append(res.calls, callRes1766{name: "Close", err: sw.Close()})
			return nil
		}
		res.calls = append(res.calls, callRes1766{name: "Flush", err: sw.Flush()})
		if c.Param("kind") == "flusherr" {
			return errors.New("after a flush")
		}
		return nil
	}
}

// bareHandler1766: a Write with no WriteHeader (the writer sends the implicit 200
// head first, celeris#1770), then the handler returns ("return") or closes the
// writer first ("close").
func bareHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1766
		defer func() { rec.results <- res }()
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return nil
		}
		_, err := sw.Write([]byte("x"))
		res.calls = append(res.calls, callRes1766{name: "Write", err: err})
		if c.Param("mode") == "close" {
			res.calls = append(res.calls, callRes1766{name: "Close", err: sw.Close()})
		}
		return nil
	}
}

// wholeHandler1766: a response written whole (c.String), then a StreamWriter taken
// and used: it is born closed, so the response stays the one "x".
func wholeHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1766
		defer func() { rec.results <- res }()
		if err := c.String(200, "x"); err != nil {
			res.fatal = "String: " + err.Error()
			return nil
		}
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return nil
		}
		res.calls = lateCalls1766(c, sw, c.Param("kind"))
		return nil
	}
}

// detTakeHandler1766: a detached Context whose writer was closed, and a take after
// the handler returned (HTTP/2: the stream's use has ended) and before done.
func detTakeHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1766
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			rec.results <- res
			return nil
		}
		done := c.Detach()
		ctx := c.Context()
		res.calls = append(res.calls, callRes1766{name: "Close", err: sw.Close()})
		returned := make(chan struct{})
		go func() {
			<-returned
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				res.fatal = "the request's context did not end after the handler returned"
			}
			sw2 := c.StreamWriter()
			if sw2 == nil {
				res.fatal = "StreamWriter() after the return returned nil"
				done()
				rec.results <- res
				return
			}
			// Before done: the request's writers are closed, so is this one.
			res.calls = append(res.calls, write1766(sw2, "take Write before done", []byte("x")))
			res.calls = append(res.calls, callRes1766{name: "take WriteHeader before done", err: sw2.WriteHeader(200, headers1766), ended: true})
			done()
			// After done the request ends (the Context is released by a goroutine of its
			// own): the same writer, then, is an ended request's.
			var last error
			for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
				if _, last = sw2.Write([]byte("x")); last != nil {
					break
				}
			}
			res.calls = append(res.calls, callRes1766{name: "take Write after done", err: last})
			rec.results <- res
		}()
		defer close(returned)
		return nil
	}
}

// cmpHandler1766: the Close answer compared with the handler-return answer.
//
//	written: c.String(200, "x"), then a StreamWriter taken and closed: a response
//	         that another path wrote whole has nothing for the Close to answer;
//	mwhdr:   a header middleware would set, then a StreamWriter closed before any
//	         WriteHeader: the answer carries it, as the handler-return answer does;
//	declared: content-length 42 set (a HEAD handler's size), then the same.
func cmpHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1766
		defer func() { rec.results <- res }()
		switch c.Param("kind") {
		case "written":
			if err := c.String(200, "x"); err != nil {
				res.fatal = "String: " + err.Error()
				return nil
			}
		case "mwhdr":
			c.SetHeader("x-mw", "1")
		case "declared":
			c.SetHeader("content-length", "42")
		}
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return nil
		}
		res.calls = append(res.calls, callRes1766{name: "Close", err: sw.Close()})
		return nil
	}
}

func detHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		kind, variant := c.Param("kind"), c.Param("variant")
		var res result1766
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			rec.results <- res
			return c.String(500, "no stream writer")
		}
		done := c.Detach()
		// How the "after" goroutine knows that the engine has finished with the
		// handler. HTTP/2: the request's context ends when the stream is released,
		// after the use ended and the answer was queued (processor.go: EndUse, the
		// 200 for a stream with no headers, then Release): deterministic. A native
		// HTTP/1 connection is the goroutine's from Detach on and the engine reads
		// nothing of it after the return: nothing to wait for. std HTTP/1: the
		// stream's context is not the request's and no hook runs after the bridge
		// marks the request over, so there is no signal: a short pause stands in,
		// and the cell accepts either answer of a Close made in that window.
		ctx, native, h2 := c.Context(), c.EngineSupportsAsyncDetach(), c.Protocol() == "2"
		returned, finished := make(chan struct{}), make(chan struct{})
		work := func() {
			switch kind {
			case "close":
				res.calls = append(res.calls, callRes1766{name: "Close", err: sw.Close()})
			case "bare":
				// A Write with no WriteHeader: the implicit head and the chunk
				// (celeris#1770); done() completes the response.
				_, err := sw.Write([]byte("x"))
				res.calls = append(res.calls, callRes1766{name: "Write", err: err})
			case "body":
				// A response that begins: done() completes it (celeris#1770).
				res.calls = append(res.calls, callRes1766{name: "WriteHeader", err: sw.WriteHeader(200, headers1766)})
				_, err := sw.Write([]byte("x"))
				res.calls = append(res.calls, callRes1766{name: "Write", err: err})
			}
			done()
			res.calls = append(res.calls, callRes1766{name: "done() (returns nothing)"})
		}
		if variant == "joined" {
			go func() { defer close(finished); work() }()
			<-finished
			rec.results <- res
			return nil
		}
		go func() {
			defer close(finished)
			<-returned
			switch {
			case h2:
				select {
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
					res.fatal = "the request's context did not end after the handler returned"
				}
			case !native:
				time.Sleep(50 * time.Millisecond)
			}
			work()
			rec.results <- res
		}()
		defer close(returned)
		return nil
	}
}

func errHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1766
		defer func() { rec.results <- res }()
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return c.String(500, "no stream writer")
		}
		if c.Param("mode") == "close" {
			res.calls = append(res.calls, callRes1766{name: "Close", err: sw.Close()})
		}
		if c.Param("kind") == "http" {
			return celeris.NewHTTPError(500, "http boom")
		}
		return errors.New("plain boom")
	}
}

// h1Complete returns the length of the first whole response at the start of
// raw (chunked or content-length), and whether there is one.
func h1Complete(raw []byte) (int, bool) {
	i := bytes.Index(raw, []byte("\r\n\r\n"))
	if i < 0 || !bytes.HasPrefix(raw, []byte("HTTP/1.")) {
		return 0, false
	}
	head := strings.ToLower(string(raw[:i]))
	body := raw[i+4:]
	if strings.Contains(head, "transfer-encoding: chunked") {
		pos := 0
		for {
			j := bytes.Index(body[pos:], []byte("\r\n"))
			if j < 0 {
				return 0, false
			}
			sz := string(body[pos : pos+j])
			if k := strings.IndexByte(sz, ';'); k >= 0 {
				sz = sz[:k]
			}
			n, err := strconv.ParseUint(strings.TrimSpace(sz), 16, 32)
			if err != nil || n > 1<<24 {
				return 0, false
			}
			if n == 0 {
				if len(body) >= pos+j+4 && string(body[pos+j+2:pos+j+4]) == "\r\n" {
					return i + 4 + pos + j + 4, true
				}
				return 0, false
			}
			end := pos + j + 2 + int(n) + 2
			if len(body) < end {
				return 0, false
			}
			pos = end
		}
	}
	if m := contentLength1766.FindStringSubmatch(head); m != nil {
		n, _ := strconv.Atoi(m[1])
		if len(body) >= n {
			return i + 4 + n, true
		}
	}
	return 0, false
}

var contentLength1766 = regexp.MustCompile(`content-length:\s*(\d+)`)

// readBounded1766 reads from the connection until the first whole response is
// in, EOF, or d has passed.
func readBounded1766(c *h1c1766, d time.Duration) (raw []byte, took time.Duration, consumed int, ended bool, rerr error) {
	start := time.Now()
	deadline := start.Add(d)
	tmp := make([]byte, 4096)
	for {
		if n, ok := h1Complete(raw); ok {
			return raw, time.Since(start), n, true, nil
		}
		_ = c.conn.SetReadDeadline(deadline)
		n, err := c.br.Read(tmp)
		raw = append(raw, tmp[:n]...)
		if err != nil {
			n2, ok := h1Complete(raw)
			return raw, time.Since(start), n2, ok, err
		}
	}
}

// logEnd1766 logs the end of a bounded read: the terminal error says an EOF (the
// peer or the server closed the connection, at took) from a deadline (nothing
// came within the bound), which "NO END WITHIN 2 s" alone could not tell apart.
func logEnd1766(t *testing.T, label string, raw []byte, took time.Duration, consumed int, ended bool, rerr error) {
	t.Helper()
	how := "no read error"
	switch {
	case rerr == nil:
	case errors.Is(rerr, io.EOF):
		how = "EOF (the connection was closed) after " + took.Round(time.Millisecond).String()
	case errors.Is(rerr, os.ErrDeadlineExceeded):
		how = "read deadline exceeded after " + took.Round(time.Millisecond).String()
	default:
		how = "read error " + rerr.Error() + " after " + took.Round(time.Millisecond).String()
	}
	t.Logf("%s: read ended with: %s", label, how)
	switch {
	case ended:
		t.Logf("%s: a whole response ended after %v: %d bytes, of them %d after its end; hex of the first 120: %s; text: %q", label, took.Round(time.Millisecond), consumed, len(raw)-consumed, hex120(raw), firstN1766(raw, 120))
	case len(raw) == 0:
		t.Logf("%s: NO END WITHIN 2 s (no bytes at all)", label)
	default:
		t.Logf("%s: NO END WITHIN 2 s (no whole response: %d bytes arrived); hex of the first 120: %s; text: %q", label, len(raw), hex120(raw), firstN1766(raw, 120))
	}
}

// runH1Answer is one HTTP/1.1 cell that asserts the whole answer: the status
// and the body, and, for an empty 200, that its framing is content-length 0,
// then the next response on the same connection. It returns what the handler
// recorded.
func runH1Answer(t *testing.T, srv *server1766, path string, status int, body string, emptyCL bool) result1766 {
	t.Helper()
	srv.rec.drain()
	c := dialH1(t, srv.addr)
	c.send(path)
	r := c.readResponse()
	res, ok := srv.rec.wait()
	if !ok {
		t.Fatalf("the handler did not finish within 10 s; the response so far: %d bytes, hex %s", len(r.raw), hex120(r.raw))
	}
	switch {
	case r.err != nil:
		t.Errorf("the response is not whole: %v; raw (%d bytes, hex of the first 120): %s", r.err, len(r.raw), hex120(r.raw))
	default:
		if r.status != status || string(r.body) != body {
			t.Errorf("the response is %d %s, want %d %q (raw hex of the first 120: %s)", r.status, short1766(r.body), status, body, hex120(r.raw))
		}
		if emptyCL && r.hdr["content-length"] != "0" {
			t.Errorf("an empty answer has headers %v, want content-length 0", r.hdr)
		}
	}
	checkH1Next(t, c)
	return res
}

// checkH2Answer asserts the frames of one stream: one HEADERS first with :status
// status, DATA that adds up to body, END_STREAM once and on the last frame, no
// RST_STREAM. With an empty body and END_STREAM on the HEADERS (an empty answer)
// there is no DATA at all.
func checkH2Answer(t *testing.T, id uint32, fs []frame1766, status, body string, loose ...bool) {
	t.Helper()
	var heads, ends, rsts, other int
	var got []byte
	endAt := -1
	for i, f := range fs {
		switch f.typ {
		case http2.FrameHeaders:
			heads++
			if heads == 1 && f.status != status {
				t.Errorf("stream %d: :status %q, want %s", id, f.status, status)
			}
		case http2.FrameData:
			got = append(got, f.data...)
		case http2.FrameRSTStream:
			rsts++
		default:
			other++
		}
		if f.endStream() {
			ends++
			if endAt < 0 {
				endAt = i
			}
		}
	}
	if len(fs) == 0 || fs[0].typ != http2.FrameHeaders || heads != 1 {
		t.Errorf("stream %d: want exactly one HEADERS, first; got %d: %s", id, heads, describe1766(fs))
	}
	if string(got) != body {
		t.Errorf("stream %d: DATA adds up to %s, want %q: %s", id, short1766(got), body, describe1766(fs))
	}
	if ends != 1 || endAt != len(fs)-1 || rsts != 0 || other != 0 {
		t.Errorf("stream %d: want END_STREAM once and last, no RST_STREAM, no other frame; got %d END_STREAM (first at %d of %d), %d RST_STREAM, %d other: %s", id, ends, endAt, len(fs), rsts, other, describe1766(fs))
	}
	if body == "" && status == "200" && len(fs) != 1 && len(loose) == 0 {
		t.Errorf("stream %d: an empty answer is one HEADERS frame with END_STREAM: %s", id, describe1766(fs))
	}
}

// runH2Answer is the h2c cell that asserts one stream's answer, then the control
// on stream 3.
func runH2Answer(t *testing.T, srv *server1766, path string, status int, body string, loose ...bool) result1766 {
	t.Helper()
	srv.rec.drain()
	c := dialH2(t, srv.addr)
	c.get(1, path)
	res, ok := srv.rec.wait()
	if !ok {
		t.Fatalf("the handler did not finish within 10 s; stream 1 so far: %s", describe1766(c.stream(1)))
	}
	c.get(3, "/next")
	if !c.settle(3) {
		t.Errorf("the control stream did not end: stream 3 %s", describe1766(c.stream(3)))
	}
	checkH2Answer(t, 1, c.stream(1), strconv.Itoa(status), body, loose...)
	checkH2Whole(t, 3, c.stream(3), markNext1766)
	if s := c.connIssues(); s != "" {
		t.Errorf("connection: %s", s)
	}
	return res
}

// detachedReturns1766 asserts what the detached goroutine's calls returned: a
// Close after the handler returned finds the response ended (ErrStreamEnded), one
// before it succeeds (nil); done() returns nothing. The control has no Close.
// Modes of detachedReturns1766: what the engine does with a Close made after the
// handler returned.
const (
	modeNativeH1 = iota // the connection is the goroutine's until done(): nil
	modeStdH1           // std HTTP/1: ErrStreamEnded, or nil if the Close beat the bridge's end
	modeH2              // HTTP/2 (native, std): ErrStreamEnded, deterministically
)

func detachedReturns1766(t *testing.T, res result1766, kind, variant string, mode int) {
	t.Helper()
	want := 1
	switch kind {
	case "close":
		want = 2
	case "body":
		want = 3
	case "bare":
		want = 2
	}
	if res.fatal != "" || len(res.calls) != want {
		t.Errorf("recorded %d calls (fatal %q), want %d: %s", len(res.calls), res.fatal, want, callsString1766(res))
		return
	}
	if kind == "bare" {
		if res.calls[0].err != nil {
			t.Errorf("Write returned %v, want nil", res.calls[0].err)
		}
		return
	}
	if kind == "body" {
		for _, k := range res.calls[:2] {
			if k.err != nil {
				t.Errorf("%s returned %v, want nil", k.name, k.err)
			}
		}
		return
	}
	if kind != "close" {
		return
	}
	err := res.calls[0].err
	// On HTTP/2 and std the response ends with the handler: a Close after it finds
	// it ended. A native HTTP/1 connection is the goroutine's until done(): the
	// Close succeeds (and is answered).
	switch {
	case variant == "after" && mode == modeH2 && !errors.Is(err, celeris.ErrStreamEnded):
		t.Errorf("Close after the handler returned = %v, want ErrStreamEnded", err)
	case variant == "after" && mode == modeStdH1 && err != nil && !errors.Is(err, celeris.ErrStreamEnded):
		t.Errorf("Close after the handler returned = %v, want ErrStreamEnded or nil", err)
	case (variant == "joined" || mode == modeNativeH1) && err != nil:
		t.Errorf("Close = %v, want nil", err)
	}
}

func TestStreamWriterDetached1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			for _, kind := range []string{"close", "noclose", "body", "bare"} {
				for _, variant := range []string{"after", "joined"} {
					name := kind + "-" + variant
					path := "/det/" + kind + "/" + variant
					if (kind == "body" || kind == "bare") && !srv.native() {
						continue // the control of the native HTTP/1 done path
					}
					t.Run("h1/"+name, func(t *testing.T) {
						if srv.native() {
							res := runDetachedH1Native(t, srv, path, kind)
							detachedReturns1766(t, res, kind, variant, modeNativeH1)
							return
						}
						// std: the empty 200 at once, the connection serves the next request.
						res := runH1Answer(t, srv, path, 200, "", true)
						detachedReturns1766(t, res, kind, variant, modeStdH1)
					})
					if kind == "body" || kind == "bare" {
						continue
					}
					t.Run("h2/"+name, func(t *testing.T) {
						// The stream ends with the handler, detached or not: one HEADERS with
						// END_STREAM and :status 200, the empty answer of a handler that sent
						// nothing, whether the goroutine's Close came before or after the return.
						res := runH2Answer(t, srv, path, 200, "")
						detachedReturns1766(t, res, kind, variant, modeH2)
					})
				}
			}
		})
	}
}

// runDetachedH1Native asserts the answer of a detached native HTTP/1 request
// (the coordinator's R5 ruling, option X-small): a request whose StreamWriter
// was taken and whose response never began is answered once, whether the Close
// before the head or the done() writes it, with ONE complete empty 200 carrying
// content-length 0 and Connection: close, and no more bytes after it (a detached
// connection serves one response; the client closes after reading
// Connection: close, the server side stays as it is). The control ("body": the
// goroutine writes a head and a chunk, then done()) gets exactly those bytes and
// nothing from done().
func runDetachedH1Native(t *testing.T, srv *server1766, path, kind string) result1766 {
	t.Helper()
	srv.rec.drain()
	c := dialH1(t, srv.addr)
	c.send(path)
	// "bare" (a Write before any WriteHeader) sends the implicit head
	// (celeris#1770): the same wire as "body". done() is the detached handler's
	// return and completes the response with the last chunk.
	if kind == "body" || kind == "bare" {
		raw, _, _, _, rerr := readBounded1766(c, 700*time.Millisecond)
		got := string(raw)
		if !strings.HasPrefix(got, "HTTP/1.1 200 OK\r\n") || !strings.Contains(strings.ToLower(got), "transfer-encoding: chunked") ||
			!strings.HasSuffix(got, "\r\n\r\n1\r\nx\r\n0\r\n\r\n") || strings.Count(got, "HTTP/1.1") != 1 || strings.Contains(strings.ToLower(got), "content-length") {
			t.Errorf("the response is %q (read ended with %v), want exactly the head, the chunk \"x\" and the last chunk from done()", got, rerr)
		}
		res, ok := srv.rec.wait()
		if !ok {
			t.Error("the goroutine did not finish")
		}
		return res
	}
	raw, took, n, ended, rerr := readBounded1766(c, 2*time.Second)
	if !ended {
		logEnd1766(t, "the answer", raw, took, n, ended, rerr)
		t.Errorf("NO END WITHIN 2 s: no complete response (%d bytes, read ended with %v)", len(raw), rerr)
	} else {
		head := strings.ToLower(string(raw[:n]))
		if !strings.HasPrefix(string(raw), "HTTP/1.1 200 OK\r\n") || !strings.Contains(head, "\r\ncontent-length: 0\r\n") ||
			!strings.Contains(head, "\r\nconnection: close\r\n") || strings.Contains(head, "transfer-encoding") {
			t.Errorf("the answer is %q, want an empty 200 with content-length: 0 and connection: close", raw[:n])
		}
		if len(raw) != n {
			t.Errorf("%d bytes after the end of the answer: %q", len(raw)-n, raw[n:])
		}
	}
	// No more bytes after it (the server does not close, the client does).
	_ = c.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if extra, err := c.br.Peek(1); err == nil {
		t.Errorf("more bytes after the answer: %q", extra)
	}
	res, ok := srv.rec.wait()
	if !ok {
		t.Error("the goroutine did not finish")
	}
	return res
}

// TestStreamWriterCloseAnswerParity1766: the answer of a Close before any
// WriteHeader is the handler-return answer on the native HTTP/1 writer: nothing
// when the response was already written whole by another path (a keep-alive
// client would read a second response as the next one), the headers middleware
// set, and for a HEAD the size the handler declared. On std the writer's own Close
// is a no-op and net/http answers at the return (observed, not compared); on HTTP/2
// the processor answers with no headers (a log line: a Close after a whole response
// is the case the h2 adapter does not guard).
func TestStreamWriterCloseAnswerParity1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			t.Run("h1/written-then-close", func(t *testing.T) {
				// Exactly the one response, then the next request's response.
				res := runH1Answer(t, srv, "/cmp/written", 200, "x", false)
				checkCloseReturns1766(t, res, 1)
			})
			t.Run("h1/middleware-header", func(t *testing.T) {
				srv.rec.drain()
				c := dialH1(t, srv.addr)
				c.send("/cmp/mwhdr")
				r := c.readResponse()
				if _, ok := srv.rec.wait(); !ok {
					t.Fatal("the handler did not finish")
				}
				if r.err != nil || r.status != 200 || len(r.body) != 0 {
					t.Errorf("the answer is %d %q (%v), want an empty 200", r.status, r.body, r.err)
				}
				if srv.native() {
					if r.hdr["x-mw"] != "1" || r.hdr["content-length"] != "0" {
						t.Errorf("the answer's headers are %v, want x-mw: 1 and content-length: 0", r.hdr)
					}
				} else {
					t.Logf("std: the answer's headers are %v (net/http answers at the return; not compared)", r.hdr)
				}
				checkH1Next(t, c)
			})
			t.Run("h1/head-declared-length", func(t *testing.T) {
				srv.rec.drain()
				c := dialH1(t, srv.addr)
				c.sendMethod("HEAD", "/cmp/declared")
				_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				var head strings.Builder
				for !strings.HasSuffix(head.String(), "\r\n\r\n") {
					l, err := c.br.ReadString('\n')
					head.WriteString(l)
					if err != nil {
						t.Fatalf("the HEAD answer is not whole: %v, got %q", err, head.String())
					}
				}
				if _, ok := srv.rec.wait(); !ok {
					t.Fatal("the handler did not finish")
				}
				h := strings.ToLower(head.String())
				switch {
				case srv.native():
					if !strings.HasPrefix(h, "http/1.1 200 ok\r\n") || !strings.Contains(h, "\r\ncontent-length: 42\r\n") || strings.Count(h, "content-length") != 1 {
						t.Errorf("the HEAD answer is %q, want 200 with the declared content-length: 42 once", head.String())
					}
				default:
					t.Logf("std: the HEAD answer is %q (not compared)", head.String())
				}
				// No body followed it: the next response is the control's.
				checkH1Next(t, c)
			})
			t.Run("h2/written-then-close", func(t *testing.T) {
				// A Close on a stream that is not a streamed response sends nothing
				// (it was a second END_STREAM DATA behind the response's own): the
				// one response, then the next request's.
				res := runH2Answer(t, srv, "/cmp/written", 200, "x")
				checkCloseReturns1766(t, res, 1)
			})
		})
	}
}

// TestStreamWriterFlushOnly1766: a writer taken and only Flushed, then the handler
// returns. The Flush sends the implicit 200 head (celeris#1770, as net/http's
// does), so the response has begun: the return ends it with no body and the next
// request on the connection is served. With an error returned after the Flush the
// response is cut, as any begun one is: on the native engines HTTP/1.1 closes the
// connection without the last chunk and HTTP/2 resets the stream. std ends it, as
// net/http does when a handler returns.
func TestStreamWriterFlushOnly1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			for _, kind := range []string{"flush", "flusherr"} {
				t.Run("h1/"+kind, func(t *testing.T) {
					var res result1766
					if kind == "flusherr" && srv.native() {
						srv.rec.drain()
						c := dialH1(t, srv.addr)
						c.send("/fl/" + kind)
						var ok bool
						if res, ok = srv.rec.wait(); !ok {
							t.Fatal("the handler did not finish")
						}
						_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
						raw, err := io.ReadAll(c.br)
						head, body, _ := strings.Cut(string(raw), "\r\n\r\n")
						if err != nil || !strings.HasPrefix(head, "HTTP/1.1 200 OK\r\n") ||
							!strings.Contains(strings.ToLower(head), "transfer-encoding: chunked") || body != "" {
							t.Errorf("got %q (read error %v), want a chunked 200 head, no last chunk, and the connection closed", raw, err)
						}
					} else {
						res = runH1Answer(t, srv, "/fl/"+kind, 200, "", false)
					}
					if len(res.calls) != 1 || res.calls[0].err != nil {
						t.Errorf("Flush returned %s, want nil", callsString1766(res))
					}
				})
				t.Run("h2/"+kind, func(t *testing.T) {
					var res result1766
					if kind == "flusherr" && srv.native() {
						srv.rec.drain()
						c := dialH2(t, srv.addr)
						c.get(1, "/fl/"+kind)
						var ok bool
						if res, ok = srv.rec.wait(); !ok {
							t.Fatal("the handler did not finish")
						}
						c.get(3, "/next")
						if !c.settle(3) {
							t.Errorf("the control stream did not end: stream 3 %s", describe1766(c.stream(3)))
						}
						fs := c.stream(1)
						if len(fs) != 2 || fs[0].typ != http2.FrameHeaders || fs[0].endStream() || fs[1].typ != http2.FrameRSTStream {
							t.Errorf("stream 1: want HEADERS and then RST_STREAM, got %s", describe1766(fs))
						}
						checkH2Whole(t, 3, c.stream(3), markNext1766)
					} else {
						// HEADERS, then an empty DATA with END_STREAM.
						res = runH2Answer(t, srv, "/fl/"+kind, 200, "", true)
					}
					if len(res.calls) != 1 || res.calls[0].err != nil {
						t.Errorf("Flush returned %s, want nil", callsString1766(res))
					}
				})
			}
		})
	}
}

// TestStreamWriterTakenAfterAWholeResponse1766: a StreamWriter taken after a
// response was written whole (c.String) is born closed: WriteHeader returns
// ErrStreamEnded, Write (len, nil) counted, Flush and Close nil, and nothing of it
// reaches the wire (on main a Write staged a chunk after the response and a
// WriteHeader a second head on native HTTP/1, DATA and HEADERS after END_STREAM on
// HTTP/2, bytes in net/http's body on std): the response is the one "x" and the
// next request on the connection is answered normally.
func TestStreamWriterTakenAfterAWholeResponse1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			for _, k := range []lateKind1766{{"write", 1, false}, {"header", 1, false}, {"flush", 1, false}, {"close", 1, false}, {"newwriter", 4, false}} {
				t.Run("h1/"+k.name, func(t *testing.T) {
					res := runH1Answer(t, srv, "/whole/"+k.name, 200, "x", false)
					checkCalls1766(t, res, k.calls)
				})
				t.Run("h2/"+k.name, func(t *testing.T) {
					res := runH2Answer(t, srv, "/whole/"+k.name, 200, "x")
					checkCalls1766(t, res, k.calls)
				})
			}
		})
	}
}

// TestStreamWriterDetachedTake1766 (HTTP/2): a detached Context whose writer was
// closed, the handler returns (the stream's use ends), and a new writer is taken
// before done: it behaves as the closed one does (Write nil, WriteHeader
// ErrStreamEnded) until the request ends; after done it is an ended request's
// (ErrStreamEnded).
func TestStreamWriterDetachedTake1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			t.Run("h2", func(t *testing.T) {
				res := runH2Answer(t, srv, "/dtake", 200, "")
				if res.fatal != "" || len(res.calls) != 4 {
					t.Fatalf("recorded %s (fatal %q), want four calls", callsString1766(res), res.fatal)
				}
				if res.calls[0].err != nil {
					t.Errorf("Close = %v, want nil", res.calls[0].err)
				}
				if w := res.calls[1]; w.err != nil || w.n != 1 || w.delta != 1 {
					t.Errorf("Write on the take before done = (%d, %v), +%d, want (1, nil), +1", w.n, w.err, w.delta)
				}
				if !errors.Is(res.calls[2].err, celeris.ErrStreamEnded) {
					t.Errorf("WriteHeader on the take before done = %v, want ErrStreamEnded", res.calls[2].err)
				}
				if !errors.Is(res.calls[3].err, celeris.ErrStreamEnded) {
					t.Errorf("Write on the take after done = %v, want ErrStreamEnded", res.calls[3].err)
				}
			})
		})
	}
}

// TestStreamWriterErrorReturn1766: the handler takes the StreamWriter and returns
// an error. Without a Close nothing was used: the error is answered as if the
// writer had never been taken, a 500 with its message. After a Close (which counts
// as a use) the response is the empty 200 that the Close wrote, and the error is
// not written (documented on Context.StreamWriter).
func TestStreamWriterErrorReturn1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			for _, mode := range []string{"close", "noclose"} {
				for _, kind := range []string{"plain", "http"} {
					name := mode + "-" + kind
					path := "/err/" + mode + "/" + kind
					status, body := 200, ""
					if mode == "noclose" {
						status, body = 500, "Internal Server Error"
						if kind == "http" {
							body = "http boom"
						}
					}
					check := func(t *testing.T, res result1766) {
						t.Helper()
						if mode == "close" {
							if len(res.calls) != 1 || res.calls[0].err != nil {
								t.Errorf("the Close returned %s, want nil", callsString1766(res))
							}
						}
					}
					t.Run("h1/"+name, func(t *testing.T) {
						check(t, runH1Answer(t, srv, path, status, body, status == 200))
					})
					t.Run("h2/"+name, func(t *testing.T) {
						check(t, runH2Answer(t, srv, path, status, body))
					})
				}
			}
		})
	}
}

// TestStreamWriterBareChunk1766 (native HTTP/1): a Write with no WriteHeader sends
// the implicit 200 head and then the chunk (celeris#1770). Nothing of the answer
// path is added behind it: the handler-return answer, the Close answer and done()
// all see a response that began, so the wire is one head, the chunk and the last
// chunk, on return and after a Close (the detached done() case is in
// TestStreamWriterDetached1766 as the "bare" kind). On the other engines the
// response is net/http's or the h2 processor's own.
func TestStreamWriterBareChunk1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			for _, tc := range []struct{ mode, want string }{{"return", "1\r\nx\r\n0\r\n\r\n"}, {"close", "1\r\nx\r\n0\r\n\r\n"}} {
				t.Run("h1/"+tc.mode, func(t *testing.T) {
					srv.rec.drain()
					c := dialH1(t, srv.addr)
					c.send("/bare/" + tc.mode)
					if !srv.native() {
						// std (a fact for celeris#1770): net/http writes the implicit head for
						// a Write with no WriteHeader, so the response is a whole 200 with the
						// body "x" (Close is a no-op there), and the connection serves the
						// next request.
						r := c.readResponse()
						if _, ok := srv.rec.wait(); !ok {
							t.Fatal("the handler did not finish")
						}
						if r.err != nil || r.status != 200 || string(r.body) != "x" {
							t.Errorf("std: the response is %d %q (%v), want a whole 200 with the body x; raw hex %s", r.status, r.body, r.err, hex120(r.raw))
						}
						checkH1Next(t, c)
						return
					}
					raw, _, n, ended, rerr := readBounded1766(c, 3*time.Second)
					head, body, _ := strings.Cut(string(raw), "\r\n\r\n")
					if !ended || len(raw) != n || !strings.HasPrefix(head, "HTTP/1.1 200 OK\r\n") ||
						!strings.Contains(strings.ToLower(head), "transfer-encoding: chunked") || body != tc.want {
						t.Errorf("the wire is %q (read ended with %v), want a chunked 200 head and then %q", raw, rerr, tc.want)
					}
					if _, ok := srv.rec.wait(); !ok {
						t.Error("the handler did not finish")
					}
					checkH1Next(t, c)
				})
			}
		})
	}
}

// TestStreamWriterBareChunkThenAnotherRequest1766 (native HTTP/1): request 1 is a
// Write with no WriteHeader, no Close, then the handler returns: the implicit
// head, the chunk and the last chunk (celeris#1770). Request 2 on the SAME
// keep-alive connection takes a writer and Closes it with nothing sent: it is
// answered with the empty 200 (the byte count the first request left is not the
// second's), and the connection serves a third.
func TestStreamWriterBareChunkThenAnotherRequest1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			t.Run("h1", func(t *testing.T) {
				srv.rec.drain()
				c := dialH1(t, srv.addr)
				c.send("/bare/return")
				if srv.native() {
					raw, _, n, ended, rerr := readBounded1766(c, 3*time.Second)
					first, body, _ := strings.Cut(string(raw), "\r\n\r\n")
					if !ended || len(raw) != n || !strings.HasPrefix(first, "HTTP/1.1 200 OK\r\n") || body != "1\r\nx\r\n0\r\n\r\n" {
						t.Errorf("request 1: the wire is %q (read ended with %v), want the head, the chunk and the last chunk", raw, rerr)
					}
				} else {
					// std (a fact for celeris#1770): net/http writes the implicit head, so
					// request 1 is a whole 200 with the body x.
					r := c.readResponse()
					if r.err != nil || r.status != 200 || string(r.body) != "x" {
						t.Errorf("std request 1: %d %q (%v), want a whole 200 with the body x", r.status, r.body, r.err)
					}
				}
				if _, ok := srv.rec.wait(); !ok {
					t.Fatal("request 1: the handler did not finish")
				}
				c.send("/fl/close")
				r2 := c.readResponse()
				if _, ok := srv.rec.wait(); !ok {
					t.Fatal("request 2: the handler did not finish")
				}
				if r2.err != nil || r2.status != 200 || len(r2.body) != 0 {
					t.Errorf("request 2 on the same connection is %d %q (%v, headers %v), want an empty 200; raw hex %s", r2.status, r2.body, r2.err, r2.hdr, hex120(r2.raw))
				}
				if srv.native() && r2.hdr["content-length"] != "0" {
					t.Errorf("request 2's answer has headers %v, want content-length 0", r2.hdr)
				}
				checkH1Next(t, c)
			})
		})
	}
}

// TestStreamWriterHeadWriteBeforeWriteHeader1766: on a HEAD request a Write with no
// WriteHeader sends the implicit 200 head and no body (celeris#1770): with a Write
// then a return, a Write then a Close, and a detached Write then done(). On the
// native HTTP/1 writer that is one chunked head and not a byte behind it. std
// answers a HEAD itself (net/http: a head with no body), asserted as such.
func TestStreamWriterHeadWriteBeforeWriteHeader1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			cases := []struct{ name, path string }{
				{"return", "/bare/return"}, {"close", "/bare/close"},
				{"detached-after", "/det/bare/after"}, {"detached-joined", "/det/bare/joined"},
			}
			for _, tc := range cases {
				t.Run("h1/"+tc.name, func(t *testing.T) {
					if !srv.native() && strings.HasPrefix(tc.name, "detached") {
						t.Logf("std: the detached bare cells are native-only")
						return
					}
					srv.rec.drain()
					c := dialH1(t, srv.addr)
					c.sendMethod("HEAD", tc.path)
					if !srv.native() {
						var head strings.Builder
						_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
						for !strings.HasSuffix(head.String(), "\r\n\r\n") {
							l, err := c.br.ReadString('\n')
							head.WriteString(l)
							if err != nil {
								t.Fatalf("std: the HEAD answer is not whole: %v, got %q", err, head.String())
							}
						}
						if !strings.HasPrefix(head.String(), "HTTP/1.1 200 OK\r\n") {
							t.Errorf("std: the HEAD answer is %q, want a 200 head", head.String())
						}
						if _, ok := srv.rec.wait(); !ok {
							t.Error("the handler did not finish")
						}
						checkH1Next(t, c)
						return
					}
					// Native: the head alone. Wait for the handler (and done() for the
					// detached cells), then a bounded wait for any byte behind it.
					if _, ok := srv.rec.wait(); !ok {
						t.Error("the handler did not finish")
					}
					raw, _, _, _, rerr := readBounded1766(c, 500*time.Millisecond)
					got := string(raw)
					if !strings.HasPrefix(got, "HTTP/1.1 200 OK\r\n") || !strings.Contains(strings.ToLower(got), "transfer-encoding: chunked") ||
						strings.Index(got, "\r\n\r\n") != len(got)-4 {
						t.Errorf("a HEAD request with a Write before any WriteHeader got %q (read ended with %v), want one chunked 200 head and nothing behind it", got, rerr)
					}
					if !strings.HasPrefix(tc.name, "detached") {
						checkH1Next(t, c)
					}
				})
			}
		})
	}
}

// TestStreamWriterNoStaleCountOnAKeepAliveConnection1766 (native HTTP/1): the byte
// count the adapter keeps of a response is that response's: after a response that
// began and wrote bytes, the next request on the same connection is answered like
// any other (a Flush-only writer gets the empty 200; a whole response followed by
// a Close gets nothing more).
func TestStreamWriterNoStaleCountOnAKeepAliveConnection1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			t.Run("h1/flush-only after a streamed response", func(t *testing.T) {
				srv.rec.drain()
				c := dialH1(t, srv.addr)
				c.send("/ctl/unclosed")
				r := c.readResponse()
				if _, ok := srv.rec.wait(); !ok {
					t.Fatal("the handler did not finish")
				}
				checkH1First(t, srv, r)
				c.send("/fl/flush")
				r2 := c.readResponse()
				if _, ok := srv.rec.wait(); !ok {
					t.Fatal("the handler did not finish")
				}
				if r2.err != nil || r2.status != 200 || len(r2.body) != 0 {
					t.Errorf("the Flush-only answer on the same connection is %d %q (%v), want an empty 200", r2.status, r2.body, r2.err)
				}
				checkH1Next(t, c)
			})
			t.Run("h1/whole response then Close after a streamed response", func(t *testing.T) {
				srv.rec.drain()
				c := dialH1(t, srv.addr)
				c.send("/ctl/closed")
				r := c.readResponse()
				if _, ok := srv.rec.wait(); !ok {
					t.Fatal("the handler did not finish")
				}
				checkH1First(t, srv, r)
				c.send("/cmp/written")
				r2 := c.readResponse()
				if _, ok := srv.rec.wait(); !ok {
					t.Fatal("the handler did not finish")
				}
				if r2.err != nil || r2.status != 200 || string(r2.body) != "x" {
					t.Errorf("the whole response on the same connection is %d %q (%v), want 200 x", r2.status, r2.body, r2.err)
				}
				checkH1Next(t, c)
			})
		})
	}
}
