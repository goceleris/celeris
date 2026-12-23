package swclose1766test

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1766: the cells. Top-level tests, every one over epoll, io_uring
// and adaptive (a skip with its reason where the runner has no io_uring) and
// std (more are in probe2_test.go: TestStreamWriterDetached1766 and
// TestStreamWriterErrorReturn1766); the skip lines are "--- SKIP: <Top>/io_uring" and "<Top>/adaptive", so the
// ci.yml allow-list entry is the one regex
//
//	TestStreamWriter[A-Za-z]+1766/(io_uring|adaptive)
//
//   - TestStreamWriterAfterClose1766: the late calls (Write, Flush, a second
//     Close, WriteHeader, a writer taken after Close, and on h2 a Write of 1 MiB)
//     made after a successful Close, from the handler's goroutine ("same") and
//     from a goroutine started before the Close and released by a channel after it
//     ("other"), on HTTP/1.1 and h2c. Wire assertions that do not depend on the
//     fix (one head, "first", one end, nothing after it, the next response on the
//     connection answered whole) and the return values of the rulings;
//   - TestStreamWriterControl1766: the same handler without late calls (and one
//     that returns without Close): must pass on main;
//   - TestStreamWriterCloseBeforeHeader1766: Close before any WriteHeader is
//     answered with the empty 200 (stage A logged what each engine did; stage B
//     asserts the ruling);
//   - TestStreamWriterCloseTwice1766: a second Close after a Close that came
//     before any WriteHeader sends nothing more than the first alone did (the
//     two wires are compared with each other, so the cell does not depend on
//     what the first Close alone does).

var headers1766 = [][2]string{{"content-type", "text/plain"}}

func register1766(s *celeris.Server, rec *rec1766) {
	s.GET("/late/:kind/:variant", lateHandler1766(rec)).Async()
	s.GET("/ctl/:variant", ctlHandler1766(rec)).Async()
	s.GET("/cb/:n", cbHandler1766(rec)).Async()
	s.GET("/next", func(c *celeris.Context) error { return c.String(200, markNext1766) }).Async()
}

// firstHalf1766 is the head and "first" that every handler but /cb sends.
func firstHalf1766(sw *celeris.StreamWriter, res *result1766) bool {
	if err := sw.WriteHeader(200, headers1766); err != nil {
		res.fatal = "WriteHeader: " + err.Error()
		return false
	}
	if n, err := sw.Write([]byte("first")); err != nil || n != 5 {
		res.fatal = "Write(first) did not write it"
		return false
	}
	return true
}

func lateHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1766
		defer func() { rec.results <- res }()
		kind, variant := c.Param("kind"), c.Param("variant")
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return c.String(500, "no stream writer")
		}
		if !firstHalf1766(sw, &res) {
			return nil
		}
		if kind == "waitdrain" {
			// Reachable on every engine and protocol: its answer after Close must be
			// the answer it gave before (ErrWaitBeforeDetach on native h1 before Detach,
			// nil on std and on an Async h2 route; it is not a refusal).
			res.drainBefore = sw.WaitDrain(context.Background(), 0)
		}
		if variant == "other" {
			// The goroutine is started before the Close and released after it by a
			// channel: the user's own order, no race with the Close. The handler
			// waits for it, so it does not outlive the handler.
			release, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				<-release
				res.calls = lateCalls1766(c, sw, kind)
			}()
			if err := sw.Close(); err != nil {
				res.fatal = "Close: " + err.Error()
			}
			close(release)
			<-done
			return nil
		}
		if err := sw.Close(); err != nil {
			res.fatal = "Close: " + err.Error()
			return nil
		}
		res.calls = lateCalls1766(c, sw, kind)
		return nil
	}
}

func write1766(w *celeris.StreamWriter, name string, data []byte) callRes1766 {
	before := w.BytesWritten()
	n, err := w.Write(data)
	return callRes1766{name: name, n: n, err: err, delta: w.BytesWritten() - before, wantN: len(data), isWrite: true}
}

func lateCalls1766(c *celeris.Context, sw *celeris.StreamWriter, kind string) []callRes1766 {
	switch kind {
	case "write":
		return []callRes1766{write1766(sw, "Write", []byte("late"))}
	case "flush":
		return []callRes1766{{name: "Flush", err: sw.Flush()}}
	case "close":
		return []callRes1766{{name: "Close#2", err: sw.Close()}}
	case "header":
		return []callRes1766{{name: "WriteHeader", err: sw.WriteHeader(200, headers1766), ended: true}}
	case "newwriter":
		sw2 := c.StreamWriter()
		if sw2 == nil {
			return []callRes1766{{name: "StreamWriter", absent: true}}
		}
		return []callRes1766{
			{name: "sw2.WriteHeader", err: sw2.WriteHeader(200, headers1766), ended: true},
			write1766(sw2, "sw2.Write", []byte("late2")),
			{name: "sw2.Flush", err: sw2.Flush()},
			{name: "sw2.Close", err: sw2.Close()},
		}
	case "huge":
		return []callRes1766{write1766(sw, "Write(1MiB)", make([]byte, 1<<20))}
	case "waitdrain":
		return []callRes1766{{name: "WaitDrain", err: sw.WaitDrain(context.Background(), 0), drain: true}}
	}
	return []callRes1766{{name: "unknown kind " + kind, absent: true}}
}

func ctlHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1766
		defer func() { rec.results <- res }()
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return c.String(500, "no stream writer")
		}
		if !firstHalf1766(sw, &res) {
			return nil
		}
		if c.Param("variant") == "closed" {
			if err := sw.Close(); err != nil {
				res.fatal = "Close: " + err.Error()
			}
		}
		return nil
	}
}

// cbHandler1766 is Close before any WriteHeader: one Close (/cb/1) or two
// (/cb/2). The returns are recorded; the cells assert only what does not depend
// on the ruling about a Close before the head.
func cbHandler1766(rec *rec1766) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		var res result1766
		defer func() { rec.results <- res }()
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return c.String(500, "no stream writer")
		}
		res.calls = append(res.calls, callRes1766{name: "Close#1", err: sw.Close()})
		if c.Param("n") == "2" {
			res.calls = append(res.calls, callRes1766{name: "Close#2", err: sw.Close()})
		}
		return nil
	}
}

// checkCalls1766 asserts the return values of the rulings: a late Write returns
// (len(data), nil) and counts len(data) in BytesWritten; a late Flush and a
// second Close return nil; WriteHeader returns celeris.ErrStreamEnded; a writer
// taken after the Close behaves the same.
func checkCalls1766(t *testing.T, res result1766, want int) {
	t.Helper()
	if res.fatal != "" {
		t.Errorf("the handler failed before its late calls: %s", res.fatal)
		return
	}
	if len(res.calls) != want {
		t.Errorf("the handler recorded %d late calls, want %d: %+v", len(res.calls), want, res.calls)
	}
	for _, k := range res.calls {
		switch {
		case k.absent:
			t.Errorf("%s: no writer", k.name)
		case k.drain:
			if (k.err == nil) != (res.drainBefore == nil) || (k.err != nil && k.err.Error() != res.drainBefore.Error()) {
				t.Errorf("WaitDrain after Close returned %v, but %v before it: a closed writer must not be taken for a refused one", k.err, res.drainBefore)
			}
		case k.ended:
			if !errors.Is(k.err, celeris.ErrStreamEnded) {
				t.Errorf("%s after Close returned %v, want an error that is celeris.ErrStreamEnded", k.name, k.err)
			}
		case k.isWrite:
			if k.err != nil || k.n != k.wantN || k.delta != int64(k.wantN) {
				t.Errorf("%s after Close returned (%d, %v) and BytesWritten grew by %d, want (%d, nil) and %d", k.name, k.n, k.err, k.delta, k.wantN, k.wantN)
			}
		default:
			if k.err != nil {
				t.Errorf("%s after Close returned %v, want nil", k.name, k.err)
			}
		}
	}
}

// runH1 is one HTTP/1.1 cell: the request, the first response's exact bytes, the
// handler's return values, and the next response on the same connection.
func runH1(t *testing.T, srv *server1766, path string, wantCalls int) {
	t.Helper()
	srv.rec.drain()
	c := dialH1(t, srv.addr)
	c.send(path)
	r := c.readResponse()
	res, ok := srv.rec.wait()
	if !ok {
		t.Fatalf("the handler did not finish within 10 s; first response so far: %d bytes, hex %s", len(r.raw), hex120(r.raw))
	}
	checkH1First(t, srv, r)
	checkCalls1766(t, res, wantCalls)
	checkH1Next(t, c)
}

// runH2 is one h2c cell: the request on stream 1, the frames of stream 1, the
// handler's return values, and the control request on stream 3.
func runH2(t *testing.T, srv *server1766, path string, wantCalls int) {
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
		t.Errorf("the control stream did not end (or the PING was not answered): stream 3 %s", describe1766(c.stream(3)))
	}
	checkH2Whole(t, 1, c.stream(1), "first")
	checkH2Whole(t, 3, c.stream(3), markNext1766)
	if s := c.connIssues(); s != "" {
		t.Errorf("connection: %s", s)
	}
	checkCalls1766(t, res, wantCalls)
}

type lateKind1766 struct {
	name   string
	calls  int  // late calls the handler records
	h2Only bool // a Write of more than a window
}

var lateKinds1766 = []lateKind1766{
	{"write", 1, false}, {"flush", 1, false}, {"close", 1, false}, {"header", 1, false}, {"newwriter", 4, false}, {"huge", 1, true}, {"waitdrain", 1, false},
}

func TestStreamWriterAfterClose1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766)
			for _, proto := range []string{"h1", "h2"} {
				t.Run(proto, func(t *testing.T) {
					for _, k := range lateKinds1766 {
						if k.h2Only && proto == "h1" {
							continue
						}
						for _, variant := range []string{"same", "other"} {
							t.Run(k.name+"-"+variant, func(t *testing.T) {
								path := "/late/" + k.name + "/" + variant
								if proto == "h1" {
									runH1(t, srv, path, k.calls)
								} else {
									runH2(t, srv, path, k.calls)
								}
							})
						}
					}
				})
			}
		})
	}
}

// TestStreamWriterControl1766: the same handler without late calls. The response
// is whole and the next one on the connection is answered, on main and after the
// fix. "unclosed" returns without Close: the engine ends the response.
func TestStreamWriterControl1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766)
			for _, variant := range []string{"closed", "unclosed"} {
				t.Run("h1/"+variant, func(t *testing.T) { runH1(t, srv, "/ctl/"+variant, 0) })
				t.Run("h2/"+variant, func(t *testing.T) { runH2(t, srv, "/ctl/"+variant, 0) })
			}
		})
	}
}

// TestStreamWriterCloseBeforeHeader1766 (it was the CloseProbe of stage A): Close
// before any WriteHeader, one Close and two, is answered with the empty 200 that
// a handler which sends nothing gets, on every engine and protocol (the ruling R4
// of celeris#1766): h1 exactly one head, content-length 0 and no body, and the
// next response on the connection; h2 exactly one HEADERS with END_STREAM and
// :status 200 on the stream, no DATA before it. The Closes return nil.
func TestStreamWriterCloseBeforeHeader1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766b)
			for _, n := range []string{"1", "2"} {
				t.Run("h1/close"+n, func(t *testing.T) {
					res := runH1Answer(t, srv, "/cb/"+n, 200, "", true)
					checkCloseReturns1766(t, res, int(n[0]-'0'))
				})
				t.Run("h2/close"+n, func(t *testing.T) {
					res := runH2Answer(t, srv, "/cb/"+n, 200, "")
					checkCloseReturns1766(t, res, int(n[0]-'0'))
				})
			}
		})
	}
}

// checkCloseReturns1766: every Close of a /cb handler returned nil.
func checkCloseReturns1766(t *testing.T, res result1766, want int) {
	t.Helper()
	if res.fatal != "" || len(res.calls) != want {
		t.Errorf("the handler recorded %d Close calls (fatal %q), want %d", len(res.calls), res.fatal, want)
	}
	for _, k := range res.calls {
		if k.err != nil {
			t.Errorf("%s returned %v, want nil", k.name, k.err)
		}
	}
}

// TestStreamWriterCloseTwice1766: a Close, then a second one, both before any
// WriteHeader, put no more on the wire than the first alone (the same request
// with one Close and with two are compared: the Date header is dropped from the
// bytes, the h2 frames are compared as type, flags and length). It does not
// assert what a Close before the head puts on the wire, nor what it returns.
var headersLen1766 = regexp.MustCompile(`HEADERS\[([^\]]*)\] len=[0-9]+`)

func TestStreamWriterCloseTwice1766(t *testing.T) {
	for _, cell := range cells1766(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1766(t, cell, register1766)
			t.Run("h1", func(t *testing.T) {
				a, _ := captureH1(t, srv, "/cb/1")
				b, _ := captureH1(t, srv, "/cb/2")
				a, b = dropDate1766(a), dropDate1766(b)
				if !bytes.Equal(a, b) {
					t.Errorf("a second Close put more on the wire.\none Close (%d bytes, hex of the first 120): %s\ntwo Closes (%d bytes, hex of the first 120): %s\none: %q\ntwo: %q", len(a), hex120(a), len(b), hex120(b), a, b)
				}
			})
			t.Run("h2", func(t *testing.T) {
				// One discarded request first: the first response a server writes
				// can carry a longer HEADERS block (the h2 header encoding of a
				// cold server), which says nothing about the number of Closes.
				captureH2(t, srv, "/cb/1")
				a, _, _, _ := captureH2(t, srv, "/cb/1")
				b, _, _, _ := captureH2(t, srv, "/cb/2")
				// The length of a HEADERS block is not compared: the first block of
				// a connection can carry one more byte (a dynamic table size update
				// when the client's SETTINGS were read first), at random.
				a, b = headersLen1766.ReplaceAllString(a, "HEADERS[$1]"), headersLen1766.ReplaceAllString(b, "HEADERS[$1]")
				if a != b {
					t.Errorf("a second Close put more on stream 1.\none Close: %s\ntwo Closes: %s", a, b)
				}
			})
		})
	}
}

var dateLine1766 = regexp.MustCompile(`(?i)\r\ndate: [^\r]*`)

func dropDate1766(b []byte) []byte { return dateLine1766.ReplaceAll(b, nil) }

func firstN1766(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return string(b)
}

func callsString1766(res result1766) string {
	s := "["
	for i, k := range res.calls {
		if i > 0 {
			s += ", "
		}
		s += k.name + "=" + errString1766(k.err)
	}
	if res.fatal != "" {
		s += " fatal: " + res.fatal
	}
	return s + "]"
}

func errString1766(err error) string {
	if err == nil {
		return "nil"
	}
	return err.Error()
}

// captureH1 sends the request, waits for the handler, sends /next, and returns
// every byte received up to the end of the control's body (or what came within
// 5 s of it): the stream's whole wire, whatever its framing. Nothing fails.
func captureH1(t *testing.T, srv *server1766, path string) ([]byte, result1766) {
	t.Helper()
	srv.rec.drain()
	c := dialH1(t, srv.addr)
	c.send(path)
	res, ok := srv.rec.wait()
	if !ok {
		t.Logf("capture %s: the handler did not finish within 10 s", path)
	}
	c.send("/next")
	var buf []byte
	tmp := make([]byte, 4096)
	deadline := time.Now().Add(5 * time.Second)
	for !bytes.Contains(buf, []byte(markNext1766)) {
		_ = c.conn.SetReadDeadline(deadline)
		n, err := c.br.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			t.Logf("capture %s: read ended after %d bytes: %v", path, len(buf), err)
			break
		}
	}
	return buf, res
}

// captureH2 sends the request on stream 1 and the control on stream 3 and
// returns the frames of both as text, the connection's issues, and the handler's
// returns. Nothing fails.
func captureH2(t *testing.T, srv *server1766, path string) (s1, s3, issues string, res result1766) {
	t.Helper()
	srv.rec.drain()
	c := dialH2(t, srv.addr)
	c.get(1, path)
	res, ok := srv.rec.wait()
	if !ok {
		t.Logf("capture %s: the handler did not finish within 10 s", path)
	}
	c.get(3, "/next")
	if !c.settle(3) {
		t.Logf("capture %s: the control stream did not end", path)
	}
	return describe1766(c.stream(1)), describe1766(c.stream(3)), c.connIssues(), res
}
