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
		returned, finished := make(chan struct{}), make(chan struct{})
		work := func() {
			if kind == "close" {
				res.calls = append(res.calls, callRes1766{name: "Close", err: sw.Close()})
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
			time.Sleep(20 * time.Millisecond)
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
func checkH2Answer(t *testing.T, id uint32, fs []frame1766, status, body string) {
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
	if body == "" && status == "200" && len(fs) != 1 {
		t.Errorf("stream %d: an empty answer is one HEADERS frame with END_STREAM: %s", id, describe1766(fs))
	}
}

// runH2Answer is the h2c cell that asserts one stream's answer, then the control
// on stream 3.
func runH2Answer(t *testing.T, srv *server1766, path string, status int, body string) result1766 {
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
	checkH2Answer(t, 1, c.stream(1), strconv.Itoa(status), body)
	checkH2Whole(t, 3, c.stream(3), markNext1766)
	if s := c.connIssues(); s != "" {
		t.Errorf("connection: %s", s)
	}
	return res
}

// detachedReturns1766 asserts what the detached goroutine's calls returned: a
// Close after the handler returned finds the response ended (ErrStreamEnded), one
// before it succeeds (nil); done() returns nothing. The control has no Close.
func detachedReturns1766(t *testing.T, res result1766, kind, variant string) {
	t.Helper()
	want := 1
	if kind == "close" {
		want = 2
	}
	if res.fatal != "" || len(res.calls) != want {
		t.Errorf("recorded %d calls (fatal %q), want %d: %s", len(res.calls), res.fatal, want, callsString1766(res))
		return
	}
	if kind != "close" {
		return
	}
	err := res.calls[0].err
	if variant == "after" && !errors.Is(err, celeris.ErrStreamEnded) {
		t.Errorf("Close after the handler returned = %v, want ErrStreamEnded", err)
	}
	if variant == "joined" && err != nil {
		t.Errorf("Close before the handler returned = %v, want nil", err)
	}
}

func TestStreamWriterDetached1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			for _, kind := range []string{"close", "noclose"} {
				for _, variant := range []string{"after", "joined"} {
					name := kind + "-" + variant
					path := "/det/" + kind + "/" + variant
					t.Run("h1/"+name, func(t *testing.T) {
						if srv.native() {
							probeDetachedH1(t, srv, cell, name, path)
							return
						}
						// std: the empty 200 at once, the connection serves the next request.
						res := runH1Answer(t, srv, path, 200, "", true)
						detachedReturns1766(t, res, kind, variant)
					})
					t.Run("h2/"+name, func(t *testing.T) {
						// The stream ends with the handler, detached or not: one HEADERS with
						// END_STREAM and :status 200, the empty answer of a handler that sent
						// nothing, whether the goroutine's Close came before or after the return.
						res := runH2Answer(t, srv, path, 200, "")
						detachedReturns1766(t, res, kind, variant)
					})
				}
			}
		})
	}
}

// probeDetachedH1 is the held case (ruling R5): a detached native HTTP/1
// connection whose stream never began writing. It asserts nothing and logs what
// the client gets (up to 2 s), then what a next request gets.
func probeDetachedH1(t *testing.T, srv *server1766, cell cell1766, name, path string) {
	t.Helper()
	srv.rec.drain()
	c := dialH1(t, srv.addr)
	c.send(path)
	raw, took, n, ended, rerr := readBounded1766(c, 2*time.Second)
	logEnd1766(t, "PROBE "+cell.name+" h1 detached "+name+": the response", raw, took, n, ended, rerr)
	res, ok := srv.rec.wait()
	t.Logf("PROBE %s h1 detached %s: the goroutine/handler returns %s (recorded: %v)", cell.name, name, callsString1766(res), ok)
	c.send("/next")
	raw2, took2, n2, ended2, rerr2 := readBounded1766(c, 2*time.Second)
	rest := raw2
	if ended && n < len(raw) {
		rest = append(append([]byte(nil), raw[n:]...), raw2...)
	}
	logEnd1766(t, "PROBE "+cell.name+" h1 detached "+name+": after /next (marker "+markNext1766+" means the connection served it)", rest, took2, n2, ended2, rerr2)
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
