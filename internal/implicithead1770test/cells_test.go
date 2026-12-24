package implicithead1770test

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/ctxkit"
)

// celeris#1770: the cells. Top-level tests, every one over epoll, io_uring and
// adaptive (a skip with its reason where the runner has no io_uring) and std,
// so the skip lines are "--- SKIP: <Top>/io_uring" and "<Top>/adaptive" and one
// regex covers every top-level test of this package:
//
//	TestImplicitHead[A-Za-z]*1770/(io_uring|adaptive)
//
//   - TestImplicitHeadFirstCall1770: for each of Write and Flush as the FIRST
//     call (no WriteHeader), on HTTP/1.1 and h2c, on a route marked Async
//     ("pool": the h2 worker pool) and one that is not ("inline": the event
//     loop): the wire has one complete 200 head with the Context's headers,
//     then the body, then the end; on h2 HEADERS before any DATA; the next
//     request on the connection is answered whole. Variants: "plain";
//     "cl" (a content-length set on the Context: the implicit head has none);
//     "bs" (a before-send function: its header change is in the head);
//     "noclose" (the handler returns without Close: the head is not repeated).
//     Close as the first call is NOT an implicit head: its answer is
//     celeris#1766's (covered by #1771), so there is no Close-first cell here
//     (the compress cells in middleware/compress keep it: CompressedStream sends
//     its own head).
//   - TestImplicitHeadHEAD1770: the same first calls on a HEAD request: answered
//     (on main a native HTTP/1.1 HEAD is never answered).
//   - TestImplicitHeadStdNoSuperfluous1770: std only: net/http logs no
//     "superfluous response.WriteHeader" for a handler that writes without
//     WriteHeader.
//   - TestImplicitHeadExplicit1770: the explicit path (WriteHeader, Write,
//     Close) still has one head and no second one (shape only).
//   - TestImplicitHeadWholeThenWriter1770: a StreamWriter taken after a whole
//     response (c.String) sends no head of its own (the guard c.streamTakenOnly).
//   - TestExplicitDeclaredLength1770: a content-length passed to the explicit
//     WriteHeader: native h1 sends none beside the chunked framing, h2 carries
//     it, std's behaviour is pinned.
//
// The probes for the pending facts (a content-length on the explicit path, the
// Context's headers on an SSE response) were moved out of this package (evidence).

const (
	bodyHello1770 = "hello"
	hdrMW1770     = "from-middleware"
)

func register1770(s *celeris.Server, rec *rec1770) {
	for _, p := range []struct {
		prefix string
		async  bool
	}{{"/pool", true}, {"/inline", false}} {
		get := s.GET(p.prefix+"/:first/:variant", implicitHandler1770(rec))
		head := s.HEAD(p.prefix+"/:first/:variant", implicitHandler1770(rec))
		if p.async {
			get.Async()
			head.Async()
		}
	}
	for _, p := range []struct {
		prefix string
		async  bool
	}{{"/explicit", true}, {"/explicit-inline", false}} {
		r := s.GET(p.prefix+"/:variant", explicitHandler1770(rec))
		if p.async {
			r.Async()
		}
	}
	s.GET("/whole", wholeHandler1770(rec)).Async()
	s.GET("/next", func(c *celeris.Context) error { return c.String(200, markNext1770) }).Async()
}

// wholeHandler1770: a response written whole (c.String), then a StreamWriter
// taken and used. The guard (c.streamTakenOnly is false here) sends no head of
// its own; what the engine does with the bytes after that is celeris#1771's.
func wholeHandler1770(rec *rec1770) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1770
		defer func() { rec.results <- res }()
		c.SetHeader("x-mw", hdrMW1770)
		if err := c.String(200, "whole"); err != nil {
			res.fatal = "String: " + err.Error()
			return nil
		}
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return nil
		}
		res.calls = append(res.calls, write1770(sw, "late Write", []byte("late")))
		return nil
	}
}

func write1770(w *celeris.StreamWriter, name string, data []byte) callRes1770 {
	before := w.BytesWritten()
	n, err := w.Write(data)
	return callRes1770{name: name, n: n, err: err, delta: w.BytesWritten() - before, want: len(data), write: true}
}

// implicitHandler1770 sets headers on the Context the way middleware does (a
// header of its own and a CORS-like one), takes the StreamWriter and makes its
// first call without WriteHeader: first is "write" or "flush". Flush is
// followed by Write(hello); both end with Close, unless the variant is
// "noclose".
func implicitHandler1770(rec *rec1770) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1770
		defer func() { rec.results <- res }()
		c.SetHeader("x-mw", hdrMW1770)
		c.SetHeader("access-control-allow-origin", "*")
		first, variant := c.Param("first"), c.Param("variant")
		if variant == "cl" {
			// A length that is not the body's: a chunked head must not carry it.
			c.SetHeader("content-length", "999")
		}
		if variant == "bs" {
			fn := func() error {
				c.SetHeader("x-before-send", "ran")
				return nil
			}
			ctxkit.BeforeSend(c, &fn)
		}
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return c.String(500, "no stream writer")
		}
		switch first {
		case "write":
			res.calls = append(res.calls, write1770(sw, "Write", []byte(bodyHello1770)))
		case "flush":
			res.calls = append(res.calls, callRes1770{name: "Flush", err: sw.Flush()})
			res.calls = append(res.calls, write1770(sw, "Write", []byte(bodyHello1770)))
		default:
			res.fatal = "unknown first call " + first
			return nil
		}
		if variant != "noclose" {
			res.calls = append(res.calls, callRes1770{name: "Close", err: sw.Close()})
		}
		return nil
	}
}

// explicitHandler1770 is the explicit path: WriteHeader, Write, Close.
func explicitHandler1770(rec *rec1770) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1770
		defer func() { rec.results <- res }()
		c.SetHeader("x-mw", hdrMW1770)
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return c.String(500, "no stream writer")
		}
		hs := [][2]string{{"content-type", "text/plain"}}
		if c.Param("variant") == "declared" {
			// A length that is the body's: valid wherever it is sent.
			hs = append(hs, [2]string{"content-length", "5"})
		}
		res.calls = append(res.calls, callRes1770{name: "WriteHeader", err: sw.WriteHeader(200, hs)})
		res.calls = append(res.calls, write1770(sw, "Write", []byte(bodyHello1770)))
		if c.Param("variant") != "noclose" {
			res.calls = append(res.calls, callRes1770{name: "Close", err: sw.Close()})
		}
		return nil
	}
}

// checkCalls1770 asserts the return values: Write returns (len(data), nil) and
// counts len(data) in BytesWritten; Flush and Close return nil.
func checkCalls1770(t *testing.T, res result1770) {
	t.Helper()
	if res.fatal != "" {
		t.Errorf("the handler failed: %s", res.fatal)
		return
	}
	for _, k := range res.calls {
		if k.err != nil {
			t.Errorf("%s returned %v, want nil", k.name, k.err)
		}
		if k.write && (k.n != k.want || k.delta != int64(k.want)) {
			t.Errorf("%s returned n=%d and counted %d in BytesWritten, want %d for both", k.name, k.n, k.delta, k.want)
		}
	}
}

func wantBody1770(string) string { return bodyHello1770 }

// chunked1770 is the exact chunked body of a native HTTP/1.1 response: one
// chunk and the terminator, or the terminator alone for an empty body.
func chunked1770(body string) string {
	if body == "" {
		return "0\r\n\r\n"
	}
	return fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(body), body)
}

type shape1770 struct {
	mode, first, variant string
}

func (s shape1770) path() string { return "/" + s.mode + "/" + s.first + "/" + s.variant }

// shapes1770 is the matrix of one engine and protocol: Write and Flush as the first call on
// both routes, plain; the other variants for a Write first on the pool route.
func shapes1770() []shape1770 {
	var out []shape1770
	for _, mode := range []string{"pool", "inline"} {
		for _, first := range []string{"write", "flush"} {
			out = append(out, shape1770{mode, first, "plain"})
		}
	}
	for _, v := range []string{"cl", "bs", "noclose"} {
		out = append(out, shape1770{"pool", "write", v})
	}
	out = append(out, shape1770{"pool", "flush", "noclose"})
	return out
}

// checkH1Head1770 asserts the head every cell shares: status 200, the
// Context's headers, a before-send function's header, no content-length the
// Context declared (HTTP/1.1 native: no content-length at all).
func checkH1Head1770(t *testing.T, srv *server1770, r h1resp1770, sh shape1770) {
	t.Helper()
	if r.status != 200 {
		t.Errorf("status %d, want 200; head %q", r.status, r.head())
	}
	if r.hdr["x-mw"] != hdrMW1770 || r.hdr["access-control-allow-origin"] != "*" {
		t.Errorf("the Context's headers are not in the head: want x-mw=%q and access-control-allow-origin=*; head %q", hdrMW1770, r.head())
	}
	if sh.variant == "bs" && r.hdr["x-before-send"] != "ran" {
		t.Errorf("the before-send function's header is not in the head: head %q", r.head())
	}
	if cl, ok := r.hdr["content-length"]; ok && cl == "999" {
		t.Errorf("the head carries the Context's content-length 999: head %q", r.head())
	}
	if srv.native() {
		if _, ok := r.hdr["content-length"]; ok {
			t.Errorf("a chunked head carries a content-length: head %q", r.head())
		}
	}
}

func TestImplicitHeadFirstCall1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, register1770)
			t.Run("h1", func(t *testing.T) {
				for _, sh := range shapes1770() {
					t.Run(sh.mode+"/"+sh.first+"/"+sh.variant, func(t *testing.T) {
						srv.rec.drain()
						c := dialH1(t, srv.addr)
						c.send(sh.path())
						r := c.readResponse(false)
						if r.err != nil {
							t.Fatalf("the response is not whole: %v; raw (%d bytes) %q", r.err, len(r.raw), r.raw)
						}
						checkH1Head1770(t, srv, r, sh)
						want := wantBody1770(sh.first)
						if string(r.body) != want {
							t.Errorf("body %s, want %q", short1770(r.body), want)
						}
						if n := r.heads(); n != 1 {
							t.Errorf("%d heads in the response, want 1: raw %q", n, r.raw)
						}
						if srv.native() {
							if !r.chunked {
								t.Errorf("not chunked: head %q", r.head())
							}
							if got, w := string(r.tail()), chunked1770(want); got != w {
								t.Errorf("chunked body bytes %q, want %q", got, w)
							}
						}
						if res, ok := srv.rec.wait(); !ok {
							t.Errorf("the handler did not return")
						} else {
							checkCalls1770(t, res)
						}
						checkH1Next(t, c)
					})
				}
			})
			t.Run("h2", func(t *testing.T) {
				for _, sh := range shapes1770() {
					t.Run(sh.mode+"/"+sh.first+"/"+sh.variant, func(t *testing.T) {
						srv.rec.drain()
						c := dialH2(t, srv.addr)
						c.get(1, sh.path())
						ended := c.waitEnded(1, readTimeout1770)
						c.get(3, "/next")
						ok := c.settle(3)
						fs := c.stream(1)
						if !ended {
							t.Errorf("stream 1 did not end: %s", describe1770(fs))
						}
						checkH2Head1770(t, srv, fs, sh, wantBody1770(sh.first), false)
						if res, ok := srv.rec.wait(); !ok {
							t.Errorf("the handler did not return")
						} else {
							checkCalls1770(t, res)
						}
						if !ok {
							t.Errorf("the control stream 3 did not end")
						}
						checkH2Next(t, c)
					})
				}
			})
		})
	}
}

// checkH2Head1770 asserts the frames of the cell's stream: HEADERS first and
// once (:status 200, the Context's headers), then DATA that adds up to want
// (none for HEAD), END_STREAM once and on the last frame, no RST_STREAM.
func checkH2Head1770(t *testing.T, srv *server1770, fs []frame1770, sh shape1770, want string, head bool) {
	t.Helper()
	var heads, ends, rsts int
	var body []byte
	endAt := -1
	for i, f := range fs {
		switch f.typ {
		case http2.FrameHeaders:
			heads++
		case http2.FrameData:
			body = append(body, f.data...)
		case http2.FrameRSTStream:
			rsts++
		}
		if f.endStream() {
			ends++
			if endAt < 0 {
				endAt = i
			}
		}
	}
	if len(fs) == 0 || fs[0].typ != http2.FrameHeaders || heads != 1 {
		t.Errorf("want exactly one HEADERS, before any DATA; got %d HEADERS: %s", heads, describe1770(fs))
		if len(fs) == 0 || fs[0].typ != http2.FrameHeaders {
			return
		}
	}
	h := fs[0]
	if h.status != "200" {
		t.Errorf(":status %q, want 200: %s", h.status, describe1770(fs))
	}
	if h.fields["x-mw"] != hdrMW1770 || h.fields["access-control-allow-origin"] != "*" {
		t.Errorf("the Context's headers are not in the HEADERS frame: %s", describe1770(fs))
	}
	if sh.variant == "bs" && h.fields["x-before-send"] != "ran" {
		t.Errorf("the before-send function's header is not in the HEADERS frame: %s", describe1770(fs))
	}
	if cl, ok := h.fields["content-length"]; ok && (cl == "999" || srv.native()) {
		t.Errorf("the HEADERS frame carries content-length %q: %s", cl, describe1770(fs))
	}
	if head {
		want = ""
	}
	if string(body) != want {
		t.Errorf("DATA adds up to %s, want %q: %s", short1770(body), want, describe1770(fs))
	}
	if ends != 1 || endAt != len(fs)-1 {
		t.Errorf("want END_STREAM once and on the last frame, got %d (first at %d of %d frames): %s", ends, endAt, len(fs), describe1770(fs))
	}
	if rsts != 0 {
		t.Errorf("%d RST_STREAM: %s", rsts, describe1770(fs))
	}
}

// checkH2Next asserts the control stream 3 is whole and the connection is clean.
func checkH2Next(t *testing.T, c *h2c1770) {
	t.Helper()
	fs := c.stream(3)
	var body []byte
	for _, f := range fs {
		body = append(body, f.data...)
	}
	if len(fs) == 0 || fs[0].typ != http2.FrameHeaders || fs[0].status != "200" || string(body) != markNext1770 {
		t.Errorf("the control stream is not whole (want HEADERS 200 and %q): %s", markNext1770, describe1770(fs))
	}
	if s := c.connIssues(); s != "" {
		t.Errorf("connection issues: %s", s)
	}
}

func TestImplicitHeadHEAD1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, register1770)
			var heads []shape1770
			for _, mode := range []string{"pool", "inline"} {
				for _, first := range []string{"write", "flush"} {
					heads = append(heads, shape1770{mode, first, "plain"})
				}
			}
			t.Run("h1", func(t *testing.T) {
				for _, sh := range heads {
					t.Run(sh.mode+"/"+sh.first, func(t *testing.T) {
						srv.rec.drain()
						c := dialH1(t, srv.addr)
						c.sendMethod("HEAD", sh.path())
						r := c.readResponse(true)
						if r.err != nil {
							t.Fatalf("the HEAD was not answered with a head: %v; raw %q", r.err, r.raw)
						}
						checkH1Head1770(t, srv, r, sh)
						if res, ok := srv.rec.wait(); !ok {
							t.Errorf("the handler did not return")
						} else {
							checkCalls1770(t, res)
						}
						// Nothing of a body follows the head: the next bytes are the
						// next response's head.
						checkH1Next(t, c)
					})
				}
			})
			t.Run("h2", func(t *testing.T) {
				for _, sh := range heads {
					t.Run(sh.mode+"/"+sh.first, func(t *testing.T) {
						srv.rec.drain()
						c := dialH2(t, srv.addr)
						c.request(1, "HEAD", sh.path())
						ended := c.waitEnded(1, readTimeout1770)
						c.get(3, "/next")
						ok := c.settle(3)
						fs := c.stream(1)
						if !ended {
							t.Errorf("stream 1 did not end: %s", describe1770(fs))
						}
						checkH2Head1770(t, srv, fs, sh, "", true)
						if res, rok := srv.rec.wait(); !rok {
							t.Errorf("the handler did not return")
						} else {
							checkCalls1770(t, res)
						}
						if !ok {
							t.Errorf("the control stream 3 did not end")
						}
						checkH2Next(t, c)
					})
				}
			})
		})
	}
}

// logCapture1770 redirects the standard logger (net/http's ErrorLog is nil on the
// std engine, so its messages go there) for the length of a test.
type logCapture1770 struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture1770) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logCapture1770) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestImplicitHeadStdNoSuperfluous1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			// std: net/http's log must not say "superfluous response.WriteHeader" (the
			// bridge no longer writes a second head at the handler's return). Every
			// engine: the response carries exactly one head (h1: one status line; h2:
			// one HEADERS frame), the handler returning without Close.
			lc := &logCapture1770{}
			if cell.engine == celeris.Std {
				oldW, oldF := log.Writer(), log.Flags()
				log.SetOutput(lc)
				defer log.SetOutput(oldW)
				defer log.SetFlags(oldF)
			}
			srv := startServer1770(t, cell, register1770)
			for _, first := range []string{"write", "flush"} {
				t.Run("h1/"+first, func(t *testing.T) {
					srv.rec.drain()
					c := dialH1(t, srv.addr)
					c.send("/pool/" + first + "/noclose")
					r := c.readResponse(false)
					if r.err != nil {
						t.Errorf("the response is not whole: %v; raw %q", r.err, r.raw)
					} else if n := r.heads(); n != 1 {
						t.Errorf("%d heads in the response, want 1: raw %q", n, r.raw)
					}
					srv.rec.wait()
					checkH1Next(t, c)
				})
				t.Run("h2/"+first, func(t *testing.T) {
					srv.rec.drain()
					c := dialH2(t, srv.addr)
					c.get(1, "/pool/"+first+"/noclose")
					c.waitEnded(1, readTimeout1770)
					c.get(3, "/next")
					c.settle(3)
					heads := 0
					for _, f := range c.stream(1) {
						if f.typ == http2.FrameHeaders {
							heads++
						}
					}
					if heads != 1 {
						t.Errorf("%d HEADERS frames on stream 1, want 1: %s", heads, describe1770(c.stream(1)))
					}
					srv.rec.wait()
				})
			}
			if cell.engine == celeris.Std {
				if got := lc.String(); strings.Contains(got, "superfluous") {
					t.Errorf("net/http logged a superfluous WriteHeader: %q", got)
				}
			}
		})
	}
}

func TestImplicitHeadExplicit1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, register1770)
			for _, mode := range []string{"explicit", "explicit-inline"} {
				t.Run("h1/"+mode, func(t *testing.T) {
					srv.rec.drain()
					c := dialH1(t, srv.addr)
					c.send("/" + mode + "/plain")
					r := c.readResponse(false)
					if r.err != nil {
						t.Fatalf("the response is not whole: %v; raw %q", r.err, r.raw)
					}
					if r.status != 200 || string(r.body) != bodyHello1770 || r.hdr["content-type"] != "text/plain" {
						t.Errorf("status %d, body %q, head %q", r.status, r.body, r.head())
					}
					if n := r.heads(); n != 1 {
						t.Errorf("%d heads in the response, want 1: raw %q", n, r.raw)
					}
					if srv.native() && string(r.tail()) != chunked1770(bodyHello1770) {
						t.Errorf("chunked body bytes %q", r.tail())
					}
					// The explicit path merges the Context's headers (celeris#1772).
					if r.hdr["x-mw"] != hdrMW1770 {
						t.Errorf("the Context's x-mw is not in the explicit head: %q", r.head())
					}
					if res, ok := srv.rec.wait(); !ok {
						t.Errorf("the handler did not return")
					} else {
						checkCalls1770(t, res)
					}
					checkH1Next(t, c)
				})
				t.Run("h2/"+mode, func(t *testing.T) {
					srv.rec.drain()
					c := dialH2(t, srv.addr)
					c.get(1, "/"+mode+"/plain")
					ended := c.waitEnded(1, readTimeout1770)
					c.get(3, "/next")
					c.settle(3)
					fs := c.stream(1)
					if !ended {
						t.Errorf("stream 1 did not end: %s", describe1770(fs))
					}
					var heads, ends int
					var body []byte
					for _, f := range fs {
						if f.typ == http2.FrameHeaders {
							heads++
						}
						body = append(body, f.data...)
						if f.endStream() {
							ends++
						}
					}
					if len(fs) == 0 || fs[0].typ != http2.FrameHeaders || fs[0].status != "200" || heads != 1 || ends != 1 || string(body) != bodyHello1770 {
						t.Errorf("want one HEADERS 200 first, %q, one END_STREAM: %s", bodyHello1770, describe1770(fs))
					} else if fs[0].fields["x-mw"] != hdrMW1770 {
						t.Errorf("the Context's x-mw is not in the explicit HEADERS frame: %s", describe1770(fs))
					}
					checkH2Next(t, c)
				})
			}
		})
	}
}

func TestImplicitHeadWholeThenWriter1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			lc := &logCapture1770{}
			if cell.engine == celeris.Std {
				oldW, oldF := log.Writer(), log.Flags()
				log.SetOutput(lc)
				defer log.SetOutput(oldW)
				defer log.SetFlags(oldF)
			}
			srv := startServer1770(t, cell, register1770)
			t.Run("h1", func(t *testing.T) {
				srv.rec.drain()
				c := dialH1(t, srv.addr)
				c.send("/whole")
				r := c.readResponse(false)
				if r.err != nil || r.status != 200 || string(r.body) != "whole" {
					t.Fatalf("the whole response is not whole: status %d body %q err %v raw %q", r.status, r.body, r.err, r.raw)
				}
				// What follows the response on the wire: no second head. (Bytes after
				// it, if any, are the engine's late-write answer, celeris#1771's.)
				_ = c.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
				extra, _ := io.ReadAll(c.br)
				t.Logf("bytes after the response: %q", extra)
				if bytes.Contains(extra, []byte("HTTP/1.1")) {
					t.Errorf("a second head went out after the whole response: %q", extra)
				}
				srv.rec.wait()
			})
			t.Run("h2", func(t *testing.T) {
				srv.rec.drain()
				c := dialH2(t, srv.addr)
				c.get(1, "/whole")
				c.waitEnded(1, readTimeout1770)
				time.Sleep(300 * time.Millisecond)
				fs := c.stream(1)
				t.Logf("frames: %s", describe1770(fs))
				heads := 0
				for _, f := range fs {
					if f.typ == http2.FrameHeaders {
						heads++
					}
				}
				if heads != 1 {
					t.Errorf("%d HEADERS frames on the stream, want 1: %s", heads, describe1770(fs))
				}
				srv.rec.wait()
			})
			// std only (the log is net/http's); on the native engines the two wire
			// assertions above are the cell.
			if cell.engine == celeris.Std {
				if got := lc.String(); strings.Contains(got, "superfluous") {
					t.Errorf("net/http logged a superfluous WriteHeader: %q", got)
				}
			}
		})
	}
}

// TestExplicitDeclaredLength1770: a content-length passed to the explicit
// StreamWriter.WriteHeader, with a body of that length (5 bytes).
//
//   - native h1: the head is chunked and carries no content-length;
//   - native h2: the content-length is carried (it matches the DATA);
//   - std h1 and h2c: net/http's behaviour, pinned: h1 frames by the declared
//     length (content-length 5, not chunked), h2c carries the field.
func TestExplicitDeclaredLength1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, register1770)
			for _, mode := range []string{"explicit", "explicit-inline"} {
				t.Run("h1/"+mode, func(t *testing.T) {
					srv.rec.drain()
					c := dialH1(t, srv.addr)
					c.send("/" + mode + "/declared")
					r := c.readResponse(false)
					if r.err != nil {
						t.Fatalf("the response is not whole: %v; raw %q", r.err, r.raw)
					}
					if r.status != 200 || string(r.body) != bodyHello1770 {
						t.Errorf("status %d body %q head %q", r.status, r.body, r.head())
					}
					if srv.native() {
						if !r.chunked {
							t.Errorf("not chunked: head %q", r.head())
						}
						if cl, ok := r.hdr["content-length"]; ok {
							t.Errorf("a chunked head carries content-length %q: head %q", cl, r.head())
						}
					} else if r.chunked || r.hdr["content-length"] != "5" {
						t.Errorf("std's pinned behaviour is content-length 5 and no chunking: head %q", r.head())
					}
					srv.rec.wait()
					checkH1Next(t, c)
				})
				t.Run("h2/"+mode, func(t *testing.T) {
					srv.rec.drain()
					c := dialH2(t, srv.addr)
					c.get(1, "/"+mode+"/declared")
					ended := c.waitEnded(1, readTimeout1770)
					c.get(3, "/next")
					c.settle(3)
					fs := c.stream(1)
					if !ended || len(fs) == 0 || fs[0].typ != http2.FrameHeaders {
						t.Fatalf("stream 1: ended %v frames %s", ended, describe1770(fs))
					}
					if fs[0].fields["content-length"] != "5" {
						t.Errorf("content-length %q in the HEADERS frame, want 5: %s", fs[0].fields["content-length"], describe1770(fs))
					}
					var body []byte
					for _, f := range fs {
						body = append(body, f.data...)
					}
					if string(body) != bodyHello1770 {
						t.Errorf("DATA %q, want %q: %s", body, bodyHello1770, describe1770(fs))
					}
					srv.rec.wait()
					checkH2Next(t, c)
				})
			}
		})
	}
}
