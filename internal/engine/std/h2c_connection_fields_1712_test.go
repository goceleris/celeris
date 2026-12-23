package std

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// celeris#1712: over HTTP/2 the std engine leaves out of a response the fields
// HTTP/2 must not carry, the connection-specific ones (RFC 9113 section 8.2.2)
// and any field a connection value names (RFC 9110 section 7.6.1), as the
// native engines do since celeris#1695. Go's HTTP/2 server removes Connection
// and Transfer-Encoding itself and passes the rest (Te, Keep-Alive,
// Proxy-Connection, Upgrade, a named field) through; the tests read what
// reaches the client with a raw framer and an HPACK decoder, because Go's own
// client hides these fields.
//
// The std engine speaks HTTP/2 as h2c only (prior knowledge, and the h2c
// upgrade): it serves with http.Server.Serve on a plain listener and has no TLS
// of its own, so there is no TLS case here. HTTP/2 over TLS reaches celeris
// handlers through ToHandler, which the root package's tests cover.

// fieldsCase1712 is one set of response fields the handler writes, with what
// the client must and must not get.
type fieldsCase1712 struct {
	name    string
	set     [][2]string // the handler's fields, names as written
	absent  []string    // lower-case names the client must not get
	present [][2]string // lower-case name and value the client must get
}

// cases1712 has every forbidden field alone, in the letter cases a handler
// can write (the std writer copies the names as given: nothing lowercases
// them before it), the fields a connection value names, and the fields that
// must stay: te with the value trailers, ordinary fields, and names that only
// look like a forbidden one.
func cases1712() []fieldsCase1712 {
	forbidden := func(name string, set [][2]string, absent ...string) fieldsCase1712 {
		return fieldsCase1712{name: name, set: set, absent: absent}
	}
	cs := []fieldsCase1712{
		forbidden("te gzip", [][2]string{{"te", "gzip"}}, "te"),
		forbidden("Te gzip", [][2]string{{"Te", "gzip"}}, "te"),
		forbidden("TE gzip", [][2]string{{"TE", "gzip"}}, "te"),
		forbidden("te trailers among others", [][2]string{{"te", "trailers, deflate"}}, "te"),
		forbidden("keep-alive", [][2]string{{"keep-alive", "timeout=5"}}, "keep-alive"),
		forbidden("Keep-Alive", [][2]string{{"Keep-Alive", "timeout=5"}}, "keep-alive"),
		forbidden("KEEP-ALIVE", [][2]string{{"KEEP-ALIVE", "timeout=5"}}, "keep-alive"),
		forbidden("proxy-connection", [][2]string{{"proxy-connection", "keep-alive"}}, "proxy-connection"),
		forbidden("Proxy-Connection", [][2]string{{"Proxy-Connection", "keep-alive"}}, "proxy-connection"),
		forbidden("upgrade", [][2]string{{"upgrade", "websocket"}}, "upgrade"),
		forbidden("UPGRADE", [][2]string{{"UPGRADE", "websocket"}}, "upgrade"),
		forbidden("transfer-encoding", [][2]string{{"transfer-encoding", "chunked"}}, "transfer-encoding"),
		forbidden("Transfer-Encoding", [][2]string{{"Transfer-Encoding", "chunked"}}, "transfer-encoding"),
		forbidden("connection keep-alive", [][2]string{{"connection", "keep-alive"}}, "connection"),
		forbidden("Connection Keep-Alive", [][2]string{{"Connection", "Keep-Alive"}}, "connection"),
		forbidden("connection names x-hop", [][2]string{{"connection", "x-hop"}, {"x-hop", "1"}}, "connection", "x-hop"),
		forbidden("Connection: X-Hop names x-hop", [][2]string{{"Connection", "X-Hop"}, {"x-hop", "1"}}, "connection", "x-hop"),
		forbidden("connection names X-Hop", [][2]string{{"connection", "x-hop"}, {"X-Hop", "1"}}, "connection", "x-hop"),
		forbidden("x-hop before its connection field", [][2]string{{"x-hop", "1"}, {"connection", "close , X-Hop,\tx-other"}, {"X-Other", "2"}},
			"connection", "x-hop", "x-other"),
		forbidden("named by the second of two connection fields", [][2]string{{"connection", "keep-alive"}, {"connection", "x-hop"}, {"x-hop", "1"}},
			"connection", "x-hop"),
		forbidden("every one together", [][2]string{{"Te", "gzip"}, {"Keep-Alive", "timeout=5"}, {"Proxy-Connection", "keep-alive"}, {"UPGRADE", "websocket"},
			{"Transfer-Encoding", "chunked"}, {"Connection", "X-Hop"}, {"x-hop", "1"}},
			"te", "keep-alive", "proxy-connection", "upgrade", "transfer-encoding", "connection", "x-hop"),
		// What stays.
		{name: "te trailers", set: [][2]string{{"te", "trailers"}}, present: [][2]string{{"te", "trailers"}}},
		{name: "TE Trailers", set: [][2]string{{"TE", "Trailers"}}, present: [][2]string{{"te", "Trailers"}}},
		{name: "ordinary fields", set: [][2]string{{"x-request-id", "abc"}, {"cache-control", "no-store"}, {"Vary", "accept"}},
			present: [][2]string{{"x-request-id", "abc"}, {"cache-control", "no-store"}, {"vary", "accept"}}},
		{name: "names that only look forbidden", set: [][2]string{{"keep-alive-x", "1"}, {"connectionx", "2"}, {"tex", "3"}, {"proxy-connection-x", "4"},
			{"x-te", "5"}, {"upgrade-x", "6"}, {"x-upgrade", "7"}, {"transfer-encoding-x", "8"}, {"te-x", "9"}, {"keepalive", "10"}, {"x-keep-alive", "11"}},
			present: [][2]string{{"keep-alive-x", "1"}, {"connectionx", "2"}, {"tex", "3"}, {"proxy-connection-x", "4"},
				{"x-te", "5"}, {"upgrade-x", "6"}, {"x-upgrade", "7"}, {"transfer-encoding-x", "8"}, {"te-x", "9"}, {"keepalive", "10"}, {"x-keep-alive", "11"}}},
		{name: "a connection value names one field, not its neighbours", set: [][2]string{{"connection", "x-hop"}, {"x-hop", "1"}, {"x-hopper", "2"}, {"x-ho", "3"}},
			absent: []string{"connection", "x-hop"}, present: [][2]string{{"x-hopper", "2"}, {"x-ho", "3"}}},
		{name: "forbidden and allowed together", set: [][2]string{{"keep-alive", "timeout=5"}, {"te", "trailers"}, {"x-request-id", "abc"}, {"Upgrade", "h2c"}, {"tex", "3"}},
			absent: []string{"keep-alive", "upgrade"}, present: [][2]string{{"te", "trailers"}, {"x-request-id", "abc"}, {"tex", "3"}}},
	}
	return cs
}

// fieldsHandler1712 answers /<case index>/<mode> with the case's fields, in a
// header list the writer receives as it is: mode "resp" through WriteResponse
// and mode "stream" through the Streamer.
type fieldsHandler1712 struct{ cases []fieldsCase1712 }

func (h fieldsHandler1712) HandleStream(_ context.Context, s *stream.Stream) error {
	var path string
	for _, kv := range s.GetHeaders() {
		if kv[0] == ":path" {
			path = kv[1]
		}
	}
	var idx int
	var mode string
	if _, err := fmt.Sscanf(path, "/%d/%s", &idx, &mode); err != nil || idx < 0 || idx >= len(h.cases) {
		return s.ResponseWriter.WriteResponse(s, 404, nil, []byte("no case"))
	}
	fields := [][2]string{{"content-type", "text/plain"}, {"x-keep", "1"}}
	fields = append(fields, h.cases[idx].set...)
	if mode == "stream" {
		st := s.ResponseWriter.(stream.Streamer)
		if err := st.WriteHeader(s, 200, fields); err != nil {
			return err
		}
		return st.Write(s, []byte("ok"))
	}
	return s.ResponseWriter.WriteResponse(s, 200, fields, []byte("ok"))
}

// h2Client1712 is an HTTP/2 client over a bare TCP connection that reads every
// frame as it is sent, GOAWAY included.
type h2Client1712 struct {
	t      *testing.T
	conn   net.Conn
	fr     *http2.Framer
	goAway bool // a GOAWAY frame was read
	dec    *hpack.Decoder
	cur    *[]hpack.HeaderField // where dec puts the fields of the header block it reads
}

func dialH2Client1712(t *testing.T, addr string) *h2Client1712 {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	c := newH2Client1712(t, conn)
	c.preface()
	return c
}

func newH2Client1712(t *testing.T, conn net.Conn) *h2Client1712 {
	c := &h2Client1712{t: t, conn: conn, fr: http2.NewFramer(conn, conn), cur: new([]hpack.HeaderField)}
	// One decoder for the connection: HPACK state lasts from stream to stream.
	c.dec = hpack.NewDecoder(4096, func(f hpack.HeaderField) { *c.cur = append(*c.cur, f) })
	return c
}

// dialUpgrade1712 opens the connection the RFC 7540 section 3.2 way: the
// request is an HTTP/1.1 GET of path with Upgrade: h2c, answered on stream 1.
func dialUpgrade1712(t *testing.T, addr, path string) *h2Client1712 {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	req := "GET " + path + " HTTP/1.1\r\nHost: std.test\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAAP__\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var head []byte
	one := make([]byte, 1)
	for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		if _, err := conn.Read(one); err != nil {
			t.Fatalf("read the upgrade response: %v (got %q)", err, head)
		}
		head = append(head, one[0])
	}
	_ = conn.SetReadDeadline(time.Time{})
	if !bytes.HasPrefix(head, []byte("HTTP/1.1 101")) {
		t.Fatalf("upgrade answered %q, want 101", head)
	}
	c := newH2Client1712(t, conn)
	c.preface()
	return c
}

func (c *h2Client1712) preface() {
	c.t.Helper()
	if _, err := io.WriteString(c.conn, http2.ClientPreface); err != nil {
		c.t.Fatalf("write preface: %v", err)
	}
	if err := c.fr.WriteSettings(); err != nil {
		c.t.Fatalf("write settings: %v", err)
	}
}

// get sends a GET on the given odd stream id.
func (c *h2Client1712) get(id uint32, path string) {
	c.t.Helper()
	var buf bytes.Buffer
	enc := hpack.NewEncoder(&buf)
	for _, kv := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", "std.test"}, {":path", path}} {
		_ = enc.WriteField(hpack.HeaderField{Name: kv[0], Value: kv[1]})
	}
	if err := c.fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: buf.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
		c.t.Fatalf("write HEADERS on stream %d: %v", id, err)
	}
}

// read reads frames until stream id has ended and returns its header fields
// and body. A GOAWAY on the way is noted in c.goAway.
func (c *h2Client1712) read(id uint32) ([]hpack.HeaderField, []byte) {
	c.t.Helper()
	var fields []hpack.HeaderField
	var body []byte
	c.cur = &fields
	ended := false
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		f, err := c.fr.ReadFrame()
		if err != nil {
			c.t.Fatalf("read a frame of stream %d: %v (fields so far %v)", id, err, fields)
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = c.fr.WriteSettingsAck()
			}
		case *http2.GoAwayFrame:
			c.goAway = true
		case *http2.RSTStreamFrame:
			if f.StreamID == id {
				c.t.Fatalf("stream %d reset: %v", id, f.ErrCode)
			}
		case *http2.HeadersFrame:
			if f.StreamID != id {
				continue
			}
			if _, err := c.dec.Write(f.HeaderBlockFragment()); err != nil {
				c.t.Fatalf("hpack: %v", err)
			}
			ended = ended || f.StreamEnded()
			if ended && f.HeadersEnded() {
				return fields, body
			}
		case *http2.ContinuationFrame:
			if f.StreamID != id {
				continue
			}
			if _, err := c.dec.Write(f.HeaderBlockFragment()); err != nil {
				c.t.Fatalf("hpack: %v", err)
			}
			if ended && f.HeadersEnded() {
				return fields, body
			}
		case *http2.DataFrame:
			if f.StreamID != id {
				continue
			}
			body = append(body, f.Data()...)
			if f.StreamEnded() {
				return fields, body
			}
		}
	}
}

// sawGoAway reads for d and reports whether a GOAWAY came, now or before.
func (c *h2Client1712) sawGoAway(d time.Duration) bool {
	c.t.Helper()
	end := time.Now().Add(d)
	for !c.goAway {
		_ = c.conn.SetReadDeadline(end)
		f, err := c.fr.ReadFrame()
		if err != nil {
			break
		}
		switch f := f.(type) {
		case *http2.GoAwayFrame:
			c.goAway = true
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = c.fr.WriteSettingsAck()
			}
		}
	}
	return c.goAway
}

// checkFields1712 holds the fields the client got to the case: the forbidden
// ones are absent, the others are the same as the handler wrote, and nothing
// else came but what Go adds (date, content-length).
func checkFields1712(t *testing.T, fields []hpack.HeaderField, c fieldsCase1712) {
	t.Helper()
	got := map[string][]string{}
	for _, f := range fields {
		got[f.Name] = append(got[f.Name], f.Value)
	}
	if s := got[":status"]; len(s) != 1 || s[0] != "200" {
		t.Errorf(":status = %q, want 200 (fields %v)", s, fields)
	}
	for _, name := range c.absent {
		if v, ok := got[name]; ok {
			t.Errorf("the client got %s: %q, which HTTP/2 must not carry (fields %v)", name, v, fields)
		}
	}
	// Go adds date, and a content-length for a body of this size that the
	// handler has written by the time it returns, whatever the mode.
	want := map[string]bool{":status": true, "content-type": true, "x-keep": true, "date": true, "content-length": true}
	if v := got["content-length"]; len(v) != 1 || v[0] != "2" {
		t.Errorf("content-length = %q, want 2", v)
	}
	if v := got["x-keep"]; len(v) != 1 || v[0] != "1" {
		t.Errorf("x-keep = %q, want 1: an ordinary field is lost", v)
	}
	if v := got["content-type"]; len(v) != 1 || v[0] != "text/plain" {
		t.Errorf("content-type = %q, want text/plain", v)
	}
	for _, p := range c.present {
		want[p[0]] = true
		if v := got[p[0]]; len(v) != 1 || v[0] != p[1] {
			t.Errorf("%s = %q, want %q: a field that is allowed is lost", p[0], v, p[1])
		}
	}
	var extra []string
	for name := range got {
		if !want[name] {
			extra = append(extra, name)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		t.Errorf("the client got fields the handler did not write or that are forbidden: %v (fields %v)", extra, fields)
	}
}

// Every case, through WriteResponse and through the Streamer, over h2c with
// prior knowledge.
func TestStdH2CLeavesOutConnectionFields1712(t *testing.T) {
	cases := cases1712()
	_, addr := startH2CEngineWith(t, fieldsHandler1712{cases}, nil, nil)
	for i, tc := range cases {
		for _, mode := range []string{"resp", "stream"} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				c := dialH2Client1712(t, addr)
				c.get(1, fmt.Sprintf("/%d/%s", i, mode))
				fields, body := c.read(1)
				checkFields1712(t, fields, tc)
				if string(body) != "ok" {
					t.Errorf("body %q, want ok", body)
				}
			})
		}
	}
}

// The h2c upgrade (RFC 7540 section 3.2) reaches the same writer: its response
// is an HTTP/2 stream too.
func TestStdH2CUpgradeLeavesOutConnectionFields1712(t *testing.T) {
	cases := cases1712()
	_, addr := startH2CEngineWith(t, fieldsHandler1712{cases}, nil, func(cfg *resource.Config) { cfg.EnableH2Upgrade = true })
	for i, tc := range cases {
		if i%4 != 0 && tc.name != "every one together" && tc.name != "names that only look forbidden" {
			continue // the upgrade path is the same writer: a sample, not every case
		}
		t.Run(tc.name, func(t *testing.T) {
			c := dialUpgrade1712(t, addr, fmt.Sprintf("/%d/resp", i))
			fields, body := c.read(1)
			checkFields1712(t, fields, tc)
			if string(body) != "ok" {
				t.Errorf("body %q, want ok", body)
			}
		})
	}
}

// A handler's own Connection: close over HTTP/2 used to reach Go's HTTP/2
// server, which answered it with the connection's GOAWAY. It is now left out
// like every connection field: the response is delivered, no GOAWAY follows,
// and the connection serves the next stream, as on the native engines.
func TestStdH2CHandlerConnectionCloseIsDropped1712(t *testing.T) {
	cases := []fieldsCase1712{
		{name: "connection close", set: [][2]string{{"connection", "close"}}, absent: []string{"connection"}},
		{name: "Connection: Close", set: [][2]string{{"Connection", "Close"}}, absent: []string{"connection"}},
		{name: "close and a named field", set: [][2]string{{"connection", "close, x-hop"}, {"x-hop", "1"}}, absent: []string{"connection", "x-hop"}},
	}
	_, addr := startH2CEngineWith(t, fieldsHandler1712{cases}, nil, nil)
	for i, tc := range cases {
		for _, mode := range []string{"resp", "stream"} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				c := dialH2Client1712(t, addr)
				c.get(1, fmt.Sprintf("/%d/%s", i, mode))
				fields, _ := c.read(1)
				checkFields1712(t, fields, tc)
				if c.sawGoAway(400 * time.Millisecond) {
					t.Errorf("a GOAWAY followed a handler's Connection: close, which HTTP/2 does not carry")
				}
				c.get(3, fmt.Sprintf("/%d/%s", i, mode))
				fields, _ = c.read(3)
				checkFields1712(t, fields, tc)
			})
		}
	}
}

// The Connection: close the bridge sets itself over HTTP/2 (the drain's GOAWAY,
// celeris#878) is not a field of the handler and stays, whatever fields the
// handler writes: the connection handed over after the drain began still gets
// its GOAWAY with the first response, a handler that wrote connection fields
// included. Same scene as TestH2CConnHandedOverDuringDrainIsSentGoAway.
func TestH2CDrainGoAwayWithHandlerConnectionFields1712(t *testing.T) {
	h := newPathHandler()
	h.extra = [][2]string{{"connection", "x-hop"}, {"x-hop", "1"}, {"keep-alive", "timeout=5"}, {"te", "gzip"}, {"x-keep", "1"}}
	testConnHandedOverDuringDrain(t, h)
}

// HTTP/1 is as it was: the same handler fields all reach the client, as they do
// from a plain net/http server given the same fields, and a handler's own
// Connection: close ends the connection.
func TestStdHTTP1KeepsEveryResponseField1712(t *testing.T) {
	cases := cases1712()
	cases = append(cases, fieldsCase1712{name: "connection close", set: [][2]string{{"connection", "close"}}})
	_, addr := startH2CEngineWith(t, fieldsHandler1712{cases}, nil, func(cfg *resource.Config) { cfg.Protocol = engine.HTTP1 })
	// A plain net/http server writing the same fields, the way the bridge does.
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var idx int
		_, _ = fmt.Sscanf(r.URL.Path, "/%d/", &idx)
		for _, f := range append([][2]string{{"content-type", "text/plain"}, {"x-keep", "1"}}, cases[idx].set...) {
			w.Header().Add(f[0], f[1])
		}
		if w.Header().Get("Content-Length") == "" {
			w.Header().Set("Content-Length", "2")
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(control.Close) // not a defer: the parallel subtests run after this function returns
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, closed := http1Head1712(t, addr, fmt.Sprintf("/%d/resp", i))
			fields := append([][2]string{{"content-type", "text/plain"}, {"x-keep", "1"}}, tc.set...)
			want, wantClosed := http1Head1712(t, control.Listener.Addr().String(), fmt.Sprintf("/%d/resp", i))
			if !slices.Equal(got, want) {
				t.Errorf("response head differs from net/http's for the same fields:\n got  %q\n want %q", got, want)
			}
			if closed != wantClosed {
				t.Errorf("connection closed after the response: %v, net/http: %v", closed, wantClosed)
			}
			// Not only equal to the control: every field the handler wrote is there.
			low := strings.ToLower(strings.Join(got, "\n"))
			for _, f := range fields {
				if strings.EqualFold(f[0], "transfer-encoding") || strings.EqualFold(f[0], "content-length") {
					continue // net/http frames the body itself; the control shows it
				}
				if !strings.Contains(low, strings.ToLower(f[0])+": "+strings.ToLower(f[1])) {
					t.Errorf("HTTP/1 response lacks %s: %s (head %q)", f[0], f[1], got)
				}
			}
			if tc.name == "connection close" && !closed {
				t.Errorf("a handler's Connection: close did not end the HTTP/1 connection")
			}
		})
	}
}

// http1Head1712 sends one HTTP/1.1 GET with keep-alive and returns the sorted
// lines of the response head (Date left out) and whether the server closed the
// connection after the response.
func http1Head1712(t *testing.T, addr, path string) ([]string, bool) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: std.test\r\n\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	br := bufio.NewReader(conn)
	var lines []string
	chunked, length := false, -1
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read the head: %v (got %q)", err, lines)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		low := strings.ToLower(line)
		switch {
		case strings.HasPrefix(low, "date:"):
			continue
		case strings.HasPrefix(low, "transfer-encoding:") && strings.Contains(low, "chunked"):
			chunked = true
		case strings.HasPrefix(low, "content-length:"):
			_, _ = fmt.Sscanf(low, "content-length: %d", &length)
		}
		lines = append(lines, line)
	}
	// The body: chunked or a length.
	switch {
	case chunked:
		for {
			size, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read a chunk size: %v", err)
			}
			var n int
			_, _ = fmt.Sscanf(strings.TrimSpace(size), "%x", &n)
			if _, err := io.CopyN(io.Discard, br, int64(n)+2); err != nil {
				t.Fatalf("read a chunk: %v", err)
			}
			if n == 0 {
				break
			}
		}
	case length >= 0:
		if _, err := io.CopyN(io.Discard, br, int64(length)); err != nil {
			t.Fatalf("read the body: %v", err)
		}
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second)) // a close that is late on a loaded runner is still a close; only a connection that stays open waits it out
	_, err = br.ReadByte()
	closed := err == io.EOF
	sort.Strings(lines)
	return lines, closed
}

// AddH2ResponseFields against the rule written again, apart from the code under
// test: the fields of an HTTP/2 response are the handler's, less those that
// are connection-specific (RFC 9113 section 8.2.2) and those a connection field
// of the same response names (RFC 9110 section 7.6.1).
func refAddH2Fields1712(headers [][2]string) http.Header {
	h := http.Header{}
	for _, f := range headers {
		name, value := f[0], f[1]
		omit := false
		switch strings.ToLower(name) {
		case "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade":
			omit = true
		case "te":
			omit = strings.ToLower(value) != "trailers"
		}
		for _, o := range headers {
			if !strings.EqualFold(o[0], "connection") {
				continue
			}
			for _, tok := range strings.Split(o[1], ",") {
				if strings.EqualFold(strings.Trim(tok, " \t"), name) {
					omit = true
				}
			}
		}
		if !omit {
			h.Add(name, value)
		}
	}
	return h
}

func TestAddH2ResponseFieldsAgainstReference1712(t *testing.T) {
	names := []string{"te", "Te", "TE", "keep-alive", "Keep-Alive", "proxy-connection", "PROXY-CONNECTION", "transfer-encoding", "Transfer-Encoding",
		"upgrade", "Upgrade", "connection", "Connection", "x-hop", "X-Hop", "x-kept", "content-type", "set-cookie", "tex", "connectionx", "keep-alive-x"}
	values := []string{"gzip", "trailers", "Trailers", "trailers, gzip", "close", "x-hop", "close , X-Hop,\tx-other", "keep-alive", "1", ""}
	var lists [][][2]string
	lists = append(lists, nil, [][2]string{{"x-kept", "1"}})
	for _, a := range names {
		for _, va := range values {
			one := [][2]string{{a, va}}
			lists = append(lists, one,
				append([][2]string{{"x-kept", "1"}}, one...),
				append(slices.Clone(one), [2]string{"x-kept", "1"}),
				append(slices.Clone(one), [2]string{"x-hop", "1"}),
				append([][2]string{{"x-hop", "1"}}, one...))
			for _, b := range []string{"connection", "Connection", "te"} {
				lists = append(lists, [][2]string{{"x-hop", "1"}, {b, "x-hop, x-kept"}, {"x-kept", "2"}, {a, va}})
			}
		}
	}
	for _, in := range lists {
		orig := slices.Clone(in)
		got := http.Header{}
		AddH2ResponseFields(got, in)
		want := refAddH2Fields1712(in)
		if !headersEqual1712(got, want) {
			t.Errorf("AddH2ResponseFields(%q) = %v, want %v", in, got, want)
		}
		if !slices.Equal(in, orig) {
			t.Errorf("the caller's fields were changed: %q, was %q", in, orig)
		}
	}
}

func headersEqual1712(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

// The three places the std engine copies a handler's fields to net/http, and
// the stream's protocol decides: HTTP/2 leaves the connection fields out,
// HTTP/1 copies everything as before.
func TestStdWritersGateOnTheProtocol1712(t *testing.T) {
	fields := [][2]string{{"content-type", "text/plain"}, {"te", "gzip"}, {"keep-alive", "timeout=5"}, {"proxy-connection", "keep-alive"},
		{"upgrade", "websocket"}, {"transfer-encoding", "chunked"}, {"connection", "x-hop"}, {"x-hop", "1"}, {"x-keep", "1"}}
	for _, proto := range []uint8{1, 2} {
		for _, path := range []string{"WriteResponse", "WriteHeader", "WriteHeader after StreamTaken"} {
			t.Run(fmt.Sprintf("HTTP%d/%s", proto, path), func(t *testing.T) {
				rec := httptest.NewRecorder()
				rw := &stdResponseWriter{w: rec}
				s := stream.NewStream(1)
				defer s.Release()
				s.SetProtoMajor(proto)
				var err error
				switch path {
				case "WriteResponse":
					err = rw.WriteResponse(s, 200, fields, []byte("ok"))
				case "WriteHeader":
					err = rw.WriteHeader(s, 200, fields)
				default:
					rw.StreamTaken()
					err = rw.WriteHeader(s, 200, fields)
				}
				if err != nil {
					t.Fatal(err)
				}
				got := rec.Header()
				if proto == 1 {
					want := http.Header{}
					for _, f := range fields {
						want.Add(f[0], f[1])
					}
					for k, v := range got {
						if k == "Content-Length" && path == "WriteResponse" {
							continue
						}
						if !slices.Equal(v, want[k]) {
							t.Errorf("HTTP/1: %s = %q, want %q", k, v, want[k])
						}
					}
					if len(got) < len(want) {
						t.Errorf("HTTP/1 copied %v, want every field %v", got, want)
					}
					return
				}
				for _, name := range []string{"Te", "Keep-Alive", "Proxy-Connection", "Upgrade", "Transfer-Encoding", "Connection", "X-Hop"} {
					if v, ok := got[name]; ok {
						t.Errorf("HTTP/2: %s = %q was copied", name, v)
					}
				}
				if got.Get("X-Keep") != "1" || got.Get("Content-Type") != "text/plain" {
					t.Errorf("HTTP/2: lost an allowed field: %v", got)
				}
			})
		}
	}
}
