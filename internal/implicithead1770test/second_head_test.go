package implicithead1770test

import (
	"bytes"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// celeris#1770: a second FINAL head on a StreamWriter sends nothing and returns nil
// on every engine and protocol, as std does (net/http logs "superfluous"); on the
// native engines it used to put a second status line into the chunked body (h1) or a
// second HEADERS frame (h2). A 1xx followed by the final head stays legal, and a 1xx
// after the final head sends nothing too.
//
//   - "final":   WriteHeader(200, x-first), WriteHeader(201, x-second), Write, Close
//   - "interim": WriteHeader(103, link), WriteHeader(200, x-first), Write, Close
//   - "late":    WriteHeader(200, x-first), WriteHeader(103, x-late), Write, Close
//
// logBuf1770 collects the standard logger's output (net/http's, on std).
type logBuf1770 struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf1770) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf1770) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func registerSecondHead1770(s *celeris.Server, rec *rec1770) {
	s.GET("/sh/:kind", func(c *celeris.Context) error {
		var res result1770
		defer func() { rec.results <- res }()
		sw := c.StreamWriter()
		if sw == nil {
			res.fatal = "StreamWriter() returned nil"
			return nil
		}
		wh := func(name string, status int, hs [][2]string) {
			res.calls = append(res.calls, callRes1770{name: name, err: sw.WriteHeader(status, hs)})
		}
		switch c.Param("kind") {
		case "final":
			wh("WriteHeader 200", 200, [][2]string{{"x-first", "1"}})
			wh("WriteHeader 201 (second final)", 201, [][2]string{{"x-second", "2"}})
		case "interim":
			wh("WriteHeader 103", 103, [][2]string{{"link", "</a.css>; rel=preload"}})
			wh("WriteHeader 200", 200, [][2]string{{"x-first", "1"}})
		case "late":
			wh("WriteHeader 200", 200, [][2]string{{"x-first", "1"}})
			wh("WriteHeader 103 (after the final)", 103, [][2]string{{"x-late", "3"}})
		}
		res.calls = append(res.calls, write1770(sw, "Write(body)", []byte(bodyHello1770)))
		res.calls = append(res.calls, callRes1770{name: "Close", err: sw.Close()})
		return nil
	}).Async()
}

func TestSecondWriteHeader1770(t *testing.T) {
	// kind: how many heads on the wire, and a field that must not be on it.
	cases := []struct {
		kind    string
		heads   int
		absent  string
		present string
	}{
		{"final", 1, "x-second", "x-first"},
		{"interim", 2, "", "x-first"},
		{"late", 1, "x-late", "x-first"},
	}
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			lb := &logBuf1770{}
			if cell.engine == celeris.Std {
				oldW, oldF := log.Writer(), log.Flags()
				log.SetOutput(lb)
				defer log.SetOutput(oldW)
				defer log.SetFlags(oldF)
			}
			srv := startServer1770(t, cell, registerSecondHead1770)
			for _, tc := range cases {
				t.Run("h1/"+tc.kind, func(t *testing.T) {
					srv.rec.drain()
					c := dialH1(t, srv.addr)
					c.send("/sh/" + tc.kind)
					_ = c.conn.SetReadDeadline(time.Now().Add(600 * time.Millisecond))
					raw, _ := io.ReadAll(c.br)
					low := strings.ToLower(string(raw))
					if n := strings.Count(string(raw), "HTTP/1.1 "); n != tc.heads {
						t.Errorf("%d status lines on the wire, want %d: %q", n, tc.heads, raw)
					}
					if tc.absent != "" && strings.Contains(low, tc.absent) {
						t.Errorf("%s is on the wire: %q", tc.absent, raw)
					}
					if !strings.Contains(low, tc.present) || !strings.Contains(string(raw), bodyHello1770) {
						t.Errorf("the first head or the body is missing: %q", raw)
					}
					if tc.kind == "interim" && !strings.Contains(string(raw), "HTTP/1.1 103") {
						t.Errorf("the 103 is missing: %q", raw)
					}
					srv.checkNil(t, tc.kind)
				})
				t.Run("h2c/"+tc.kind, func(t *testing.T) {
					srv.rec.drain()
					c := dialH2(t, srv.addr)
					c.get(1, "/sh/"+tc.kind)
					ended := c.waitEnded(1, readTimeout1770)
					time.Sleep(100 * time.Millisecond)
					fs := c.stream(1)
					heads, endAt, ends := 0, -1, 0
					var body []byte
					for i, f := range fs {
						if f.typ == http2.FrameHeaders {
							heads++
							if tc.absent != "" {
								if _, bad := f.fields[tc.absent]; bad {
									t.Errorf("%s is in a HEADERS frame: %s", tc.absent, describe1770(fs))
								}
							}
						}
						body = append(body, f.data...)
						if f.endStream() {
							ends++
							if endAt < 0 {
								endAt = i
							}
						}
					}
					if !ended || heads != tc.heads || ends != 1 || endAt != len(fs)-1 || string(body) != bodyHello1770 {
						t.Errorf("want %d HEADERS, one END_STREAM last, body %q: ended %v %s", tc.heads, bodyHello1770, ended, describe1770(fs))
					}
					for _, f := range fs {
						if f.typ == http2.FrameRSTStream {
							t.Errorf("RST_STREAM: %s", describe1770(fs))
						}
					}
					srv.checkNil(t, tc.kind)
				})
			}
			if cell.engine == celeris.Std {
				t.Logf("SECONDHEAD std log: %q", lb.String())
			}
		})
	}
}

// checkNil asserts that every WriteHeader (and Write and Close) the handler of the
// last request made returned nil.
func (s *server1770) checkNil(t *testing.T, kind string) {
	t.Helper()
	res, ok := s.rec.wait()
	if !ok {
		t.Errorf("%s: the handler did not return", kind)
		return
	}
	if res.fatal != "" {
		t.Errorf("%s: %s", kind, res.fatal)
	}
	for _, k := range res.calls {
		if k.err != nil {
			t.Errorf("%s: %s returned %v, want nil", kind, k.name, k.err)
		}
	}
}
