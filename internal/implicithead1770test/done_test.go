package implicithead1770test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// celeris#1770: calling done without a Close completes the response, on every
// engine and protocol, and a response that is cut is never taken for a whole one.
// DONECELL lines record what each cell did.

const (
	bodyDone1770 = "hello"
	waitDone1770 = 3 * time.Second
)

// doneHandler1770 detaches, sends what kind says through a StreamWriter from a
// goroutine and never closes it (but for "closed"). mode "after": the goroutine
// starts its writes once the handler has returned; "joined": the handler waits.
func doneHandler1770(inlineMode string) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		kind, mode := strings.Clone(c.Param("kind")), inlineMode
		if mode == "" {
			mode = strings.Clone(c.Param("mode"))
		}
		done := c.Detach()
		// In mode "after" the writer is taken here: a take from the goroutine
		// while the handler returns is not a supported order.
		var taken *celeris.StreamWriter
		if mode == "after" {
			taken = c.StreamWriter()
		}
		send := func() {
			sw := taken
			if sw == nil {
				sw = c.StreamWriter()
			}
			if sw == nil {
				return
			}
			switch kind {
			case "implicit":
				_, _ = sw.Write([]byte(bodyDone1770))
				return
			case "flush":
				_ = sw.Flush()
				return
			case "empty-write":
				_, _ = sw.Write(nil)
				return
			case "head-only":
				_ = sw.WriteHeader(200, [][2]string{{"x-k", "1"}})
				return
			case "interim":
				_ = sw.WriteHeader(103, [][2]string{{"link", "</a.css>"}})
				return
			case "short":
				_ = sw.WriteHeader(200, [][2]string{{"content-length", "10"}})
			default:
				_ = sw.WriteHeader(200, [][2]string{{"x-k", "1"}})
			}
			_, _ = sw.Write([]byte(bodyDone1770))
			switch kind {
			case "closed":
				_ = sw.Close()
			case "handler-panic", "goroutine-panic":
				_ = sw.Flush()
				panic("boom1770")
			}
		}
		switch kind {
		case "handler-error", "handler-panic":
			// The handler itself fails after its response began, with done deferred.
			func() {
				defer done()
				send()
			}()
			return errors.New("late1770")
		}
		finished, returned := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(finished)
			if mode == "after" {
				<-returned
				time.Sleep(30 * time.Millisecond) // the handler returns behind the close
			}
			defer func() { _ = recover() }()
			defer done()
			send()
		}()
		if mode == "after" {
			close(returned)
		} else {
			<-finished
		}
		return nil
	}
}

func registerDone1770(s *celeris.Server, _ *rec1770) {
	s.GET("/done/:kind/:mode", doneHandler1770("")).Async()
	s.HEAD("/done/:kind/:mode", doneHandler1770("")).Async()
	s.GET("/idone/:kind", doneHandler1770("joined")) // on the event loop on the native engines
}

// outcome1770 is how a response ended for the client.
type outcome1770 struct {
	end    string // "whole", "cut" (closed or reset before the end) or "waiting"
	status int
	body   string
	conn   string // HTTP/1.1: "open" or "closed" after a whole response
	detail string
}

func (o outcome1770) String() string {
	s := fmt.Sprintf("%s status=%d body=%q", o.end, o.status, o.body)
	if o.conn != "" {
		s += " conn=" + o.conn
	}
	return s + " " + o.detail
}

func doneH1(t *testing.T, addr, method, path string) (o outcome1770) {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = nc.Close() }()
	var raw bytes.Buffer
	br := bufio.NewReader(io.TeeReader(nc, &raw))
	_ = nc.SetDeadline(time.Now().Add(waitDone1770))
	if _, err := fmt.Fprintf(nc, "%s %s HTTP/1.1\r\nHost: done1770\r\n\r\n", method, path); err != nil {
		t.Fatalf("send: %v", err)
	}
	fail := func(err error) outcome1770 {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			o.end = "waiting"
		} else {
			o.end = "cut"
		}
		o.detail = fmt.Sprintf("(%v; %d bytes %q)", err, raw.Len(), short1770(raw.Bytes()))
		return o
	}
	var resp *http.Response
	for {
		resp, err = http.ReadResponse(br, &http.Request{Method: method})
		if err != nil {
			return fail(err)
		}
		if resp.StatusCode >= 200 {
			break
		}
	}
	o.status = resp.StatusCode
	body, err := io.ReadAll(resp.Body)
	o.body = string(body)
	if err != nil {
		return fail(err)
	}
	o.end = "whole"
	_ = nc.SetReadDeadline(time.Now().Add(1200 * time.Millisecond))
	var ne net.Error
	switch b, err := br.Peek(1); {
	case err == nil:
		o.conn = fmt.Sprintf("open with stray bytes %q", b)
	case errors.As(err, &ne) && ne.Timeout():
		o.conn = "open"
	default:
		o.conn = "closed"
	}
	if resp.Close {
		o.detail = "connection: close"
	}
	return o
}

func doneH2(t *testing.T, addr, method, path string) (o outcome1770) {
	t.Helper()
	c := dialH2(t, addr)
	c.request(1, method, path)
	ended := c.waitEnded(1, waitDone1770)
	var body []byte
	declared := ""
	fs := c.stream(1)
	for _, f := range fs {
		if f.typ == http2.FrameData {
			body = append(body, f.data...)
		}
		if f.typ == http2.FrameHeaders && f.status != "" && !strings.HasPrefix(f.status, "1") {
			o.status, _ = strconv.Atoi(f.status)
			declared = f.fields["content-length"]
		}
	}
	o.body = string(body)
	switch {
	case !ended:
		o.end = "waiting"
	case fs[len(fs)-1].typ == http2.FrameRSTStream:
		o.end = "cut"
	case declared != "" && method != "HEAD" && declared != fmt.Sprint(len(body)):
		// Ended short of its declared length: malformed (RFC 9113 section
		// 8.1.1), a client does not take it for whole.
		o.end = "cut"
	default:
		o.end = "whole"
	}
	o.detail = describe1770(fs)
	return o
}

func TestDoneCompletes1770(t *testing.T) {
	kinds := []string{"bytes", "implicit", "flush", "empty-write", "head-only", "interim", "closed", "short", "goroutine-panic", "handler-error", "handler-panic"}
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerDone1770)
			run := func(proto, path, kind, mode string) {
				t.Run(proto+"/"+mode+"/"+kind, func(t *testing.T) {
					var o outcome1770
					if proto == "h2c" {
						o = doneH2(t, srv.addr, "GET", path)
					} else {
						o = doneH1(t, srv.addr, "GET", path)
					}
					t.Logf("DONECELL %s %s %s %s: %s", cell.name, proto, mode, kind, o)
					checkDone1770(t, srv.native(), proto, mode, kind, o)
				})
			}
			for _, kind := range kinds {
				for _, mode := range []string{"joined", "after"} {
					if mode == "after" && (kind == "handler-error" || kind == "handler-panic") {
						continue // the handler sends these itself
					}
					run("h1", "/done/"+kind+"/"+mode, kind, mode)
					run("h2c", "/done/"+kind+"/"+mode, kind, mode)
				}
				run("h1", "/idone/"+kind, kind, "inline")
			}
		})
	}
}

// checkDone1770: nothing waits, anywhere; a whole response has its body; a cut
// one is not taken for whole where the engine can tell (native; net/http ends a
// response whose handler returned, whatever it swallowed).
func checkDone1770(t *testing.T, native bool, proto, mode, kind string, o outcome1770) {
	t.Helper()
	if o.end == "waiting" {
		t.Errorf("the client is left waiting: %s", o)
		return
	}
	// On net/http and HTTP/2 a goroutine that starts after the handler returned
	// is refused; what the client gets is the handler's return.
	if mode == "after" && (!native || proto == "h2c") {
		return
	}
	cutKind := kind == "short" || kind == "goroutine-panic" || kind == "handler-error" || kind == "handler-panic"
	if cutKind {
		switch {
		case kind == "short":
		case !native: // std: net/http ends what its handler returned from
			return
		}
		if o.end != "cut" {
			t.Errorf("a cut response was taken for whole: %s", o)
		}
		return
	}
	want := bodyDone1770
	if kind == "flush" || kind == "empty-write" || kind == "head-only" || kind == "interim" {
		want = ""
	}
	if o.end != "whole" || o.status != 200 || o.body != want {
		t.Errorf("want a whole 200 with body %q: %s", want, o)
	}
}

// head1770 is a response head without the date, its fields sorted.
func head1770(list [][2]string) []string {
	var out []string
	for _, h := range list {
		if n := strings.ToLower(h[0]); n != "date" {
			out = append(out, n+": "+h[1])
		}
	}
	slices.Sort(out)
	return out
}

func registerHead1770(s *celeris.Server, _ *rec1770) {
	// declared marks the handler's Content-Length, as a handler answering HEAD does.
	prep := func(c *celeris.Context) {
		c.SetHeader("x-mw", "1")
		if c.Query("declared") != "" {
			c.SetHeader("content-length", "1234")
		}
	}
	h := func(c *celeris.Context) error {
		prep(c)
		switch kind := c.Param("kind"); kind {
		case "nothing":
			return nil
		default:
			sw := c.StreamWriter()
			switch kind {
			case "close":
				return sw.Close()
			case "write":
				_, _ = sw.Write([]byte(bodyDone1770))
			case "flush":
				_ = sw.Flush()
			case "empty-write":
				_, _ = sw.Write(nil)
			}
			return sw.Close()
		}
	}
	s.GET("/h/:kind", h).Async()
	s.HEAD("/h/:kind", h).Async()
}

type answer1770 struct {
	status int
	head   []string
	body   string
	next   bool // the connection served another request
}

func askH1(t *testing.T, addr, method, path string) answer1770 {
	t.Helper()
	c := dialH1(t, addr)
	c.sendMethod(method, path)
	r := c.readResponse(method == "HEAD")
	if r.err != nil {
		t.Fatalf("%s %s: %v (%q)", method, path, r.err, r.raw)
	}
	c.sendMethod("GET", "/h/nothing")
	n := c.readResponse(false)
	return answer1770{status: r.status, head: head1770(r.list), body: string(r.body), next: n.err == nil && n.status == 200 && n.heads() == 1}
}

func askH2(t *testing.T, addr, method, path string) answer1770 {
	t.Helper()
	c := dialH2(t, addr)
	c.request(1, method, path)
	if !c.waitEnded(1, waitDone1770) {
		t.Fatalf("%s %s: stream not ended: %s", method, path, describe1770(c.stream(1)))
	}
	a := answer1770{next: true}
	for _, f := range c.stream(1) {
		switch f.typ {
		case http2.FrameHeaders:
			a.status, _ = strconv.Atoi(f.status)
			for _, h := range head1770(f.list) {
				if !strings.HasPrefix(h, ":status") {
					a.head = append(a.head, h)
				}
			}
		case http2.FrameData:
			a.body += string(f.data)
		case http2.FrameRSTStream:
			t.Fatalf("%s %s: reset: %s", method, path, describe1770(c.stream(1)))
		}
	}
	return a
}

// The StreamWriter type doc: a Close before any WriteHeader, Write or Flush ends
// the response with the empty 200 that a handler which sends nothing gets. And a
// HEAD answer that begins with a Write or Flush keeps the Content-Length set on
// the Context (celeris#1770).
func TestCloseFirstAndHeadLength1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerHead1770)
			for _, proto := range []struct {
				name string
				ask  func(*testing.T, string, string, string) answer1770
			}{{"h1", askH1}, {"h2c", askH2}} {
				for _, method := range []string{"GET", "HEAD"} {
					for _, q := range []string{"", "?declared=1"} {
						if method == "GET" && q != "" {
							continue // a GET that declares a length it does not write is another subject
						}
						t.Run(proto.name+"/"+method+q+"/close-first", func(t *testing.T) {
							nothing := proto.ask(t, srv.addr, method, "/h/nothing"+q)
							closed := proto.ask(t, srv.addr, method, "/h/close"+q)
							t.Logf("CLOSEFIRST %s %s %s%s: nothing %+v; close %+v", cell.name, proto.name, method, q, nothing, closed)
							if nothing.status != closed.status || nothing.body != closed.body || !slices.Equal(nothing.head, closed.head) || !closed.next {
								t.Errorf("a Close before any use answers %+v, a handler that sends nothing %+v", closed, nothing)
							}
						})
					}
				}
				for _, kind := range []string{"write", "flush", "empty-write"} {
					for _, q := range []string{"", "?declared=1"} {
						t.Run(proto.name+"/HEAD"+q+"/"+kind, func(t *testing.T) {
							a := proto.ask(t, srv.addr, "HEAD", "/h/"+kind+q)
							t.Logf("HEADLENCELL %s %s %s%s: %+v", cell.name, proto.name, kind, q, a)
							var lengths, chunked []string
							for _, h := range a.head {
								if v, ok := strings.CutPrefix(h, "content-length: "); ok {
									lengths = append(lengths, v)
								}
								if strings.HasPrefix(h, "transfer-encoding") {
									chunked = append(chunked, h)
								}
							}
							if a.status != 200 || a.body != "" || !a.next {
								t.Errorf("want a 200 head with no body and the connection serving on: %+v", a)
							}
							if q != "" {
								if !slices.Equal(lengths, []string{"1234"}) || len(chunked) != 0 {
									t.Errorf("content-length %v, transfer-encoding %v; want the declared 1234 alone", lengths, chunked)
								}
							} else if srv.native() && len(lengths) != 0 {
								t.Errorf("a length %v that nobody declared", lengths)
							}
						})
					}
				}
			}
		})
	}
}
