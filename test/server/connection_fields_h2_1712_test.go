package celeris_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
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

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
)

// celeris#1712: over HTTP/2, the std engine and celeris.ToHandler (on a net/http
// server, h2c or TLS) leave out of a response the fields HTTP/2 must not carry:
// the connection-specific ones (RFC 9113 section 8.2.2) and any field a
// connection value names (RFC 9110 section 7.6.1), as the native engines do
// since celeris#1695. Go's HTTP/2 server removes Connection and
// Transfer-Encoding on its own and passes Te, Keep-Alive, Proxy-Connection,
// Upgrade and a named field through. What reaches the client is read with a raw
// framer and an HPACK decoder, because Go's own client hides these fields.
//
// The std engine serves HTTP/2 as h2c only (prior knowledge and the upgrade): it
// has no TLS of its own, so its test has no TLS case. HTTP/2 over TLS reaches
// celeris handlers through ToHandler, on a net/http server with TLS.

// fieldsCase1712 is one set of fields the handler writes, and what the client
// must and must not get.
type fieldsCase1712 struct {
	name    string
	set     [][2]string // the handler's fields, names as written
	absent  []string    // lower-case names the client must not get
	present [][2]string // lower-case name and value the client must get
}

func cases1712() []fieldsCase1712 {
	forbidden := func(name string, set [][2]string, absent ...string) fieldsCase1712 {
		return fieldsCase1712{name: name, set: set, absent: absent}
	}
	return []fieldsCase1712{
		forbidden("te gzip", [][2]string{{"te", "gzip"}}, "te"),
		forbidden("Te gzip", [][2]string{{"Te", "gzip"}}, "te"),
		forbidden("TE gzip", [][2]string{{"TE", "gzip"}}, "te"),
		forbidden("keep-alive", [][2]string{{"keep-alive", "timeout=5"}}, "keep-alive"),
		forbidden("Keep-Alive", [][2]string{{"Keep-Alive", "timeout=5"}}, "keep-alive"),
		forbidden("proxy-connection", [][2]string{{"proxy-connection", "keep-alive"}}, "proxy-connection"),
		forbidden("Proxy-Connection", [][2]string{{"Proxy-Connection", "keep-alive"}}, "proxy-connection"),
		forbidden("upgrade", [][2]string{{"upgrade", "websocket"}}, "upgrade"),
		forbidden("UPGRADE", [][2]string{{"UPGRADE", "websocket"}}, "upgrade"),
		forbidden("transfer-encoding", [][2]string{{"transfer-encoding", "chunked"}}, "transfer-encoding"),
		forbidden("Transfer-Encoding", [][2]string{{"Transfer-Encoding", "chunked"}}, "transfer-encoding"),
		forbidden("connection keep-alive", [][2]string{{"connection", "keep-alive"}}, "connection"),
		forbidden("connection names x-hop", [][2]string{{"connection", "x-hop"}, {"x-hop", "1"}}, "connection", "x-hop"),
		forbidden("Connection: X-Hop names x-hop", [][2]string{{"Connection", "X-Hop"}, {"x-hop", "1"}}, "connection", "x-hop"),
		forbidden("connection names X-Hop", [][2]string{{"connection", "x-hop"}, {"X-Hop", "1"}}, "connection", "x-hop"),
		forbidden("x-hop before its connection field", [][2]string{{"x-hop", "1"}, {"connection", "close , X-Hop,\tx-other"}, {"X-Other", "2"}},
			"connection", "x-hop", "x-other"),
		forbidden("every one together", [][2]string{{"Te", "gzip"}, {"Keep-Alive", "timeout=5"}, {"Proxy-Connection", "keep-alive"}, {"UPGRADE", "websocket"},
			{"Transfer-Encoding", "chunked"}, {"Connection", "X-Hop"}, {"x-hop", "1"}},
			"te", "keep-alive", "proxy-connection", "upgrade", "transfer-encoding", "connection", "x-hop"),
		{name: "te trailers", set: [][2]string{{"te", "trailers"}}, present: [][2]string{{"te", "trailers"}}},
		{name: "TE Trailers", set: [][2]string{{"TE", "Trailers"}}, present: [][2]string{{"te", "Trailers"}}},
		{name: "ordinary fields", set: [][2]string{{"x-request-id", "abc"}, {"cache-control", "no-store"}, {"Vary", "accept"}},
			present: [][2]string{{"x-request-id", "abc"}, {"cache-control", "no-store"}, {"vary", "accept"}}},
		{name: "names that only look forbidden", set: [][2]string{{"keep-alive-x", "1"}, {"connectionx", "2"}, {"tex", "3"}, {"proxy-connection-x", "4"},
			{"x-te", "5"}, {"upgrade-x", "6"}, {"x-upgrade", "7"}, {"transfer-encoding-x", "8"}, {"te-x", "9"}, {"keepalive", "10"}},
			present: [][2]string{{"keep-alive-x", "1"}, {"connectionx", "2"}, {"tex", "3"}, {"proxy-connection-x", "4"},
				{"x-te", "5"}, {"upgrade-x", "6"}, {"x-upgrade", "7"}, {"transfer-encoding-x", "8"}, {"te-x", "9"}, {"keepalive", "10"}}},
		{name: "a connection value names one field, not its neighbours", set: [][2]string{{"connection", "x-hop"}, {"x-hop", "1"}, {"x-hopper", "2"}, {"x-ho", "3"}},
			absent: []string{"connection", "x-hop"}, present: [][2]string{{"x-hopper", "2"}, {"x-ho", "3"}}},
		{name: "forbidden and allowed together", set: [][2]string{{"keep-alive", "timeout=5"}, {"te", "trailers"}, {"x-request-id", "abc"}, {"Upgrade", "h2c"}, {"tex", "3"}},
			absent: []string{"keep-alive", "upgrade"}, present: [][2]string{{"te", "trailers"}, {"x-request-id", "abc"}, {"tex", "3"}}},
	}
}

// modes1712 are the ways a handler writes its response: see writeCase1712.
var modes1712 = []string{"ctx", "stream"}

// writeCase1712 writes case idx as a celeris handler: mode "ctx" through
// Context.SetHeader and Blob (the context lowercases the names), mode "stream"
// through StreamWriter().WriteHeader, which keeps the names as written.
func writeCase1712(c *celeris.Context, cases []fieldsCase1712, idx int, mode string) error {
	if mode == "stream" {
		sw := c.StreamWriter()
		fields := append([][2]string{{"content-type", "text/plain"}, {"x-keep", "1"}}, cases[idx].set...)
		if err := sw.WriteHeader(200, fields); err != nil {
			return err
		}
		if _, err := sw.Write([]byte("ok")); err != nil {
			return err
		}
		return sw.Close()
	}
	c.SetHeader("x-keep", "1")
	for _, f := range cases[idx].set {
		c.SetHeader(f[0], f[1])
	}
	return c.Blob(200, "text/plain", []byte("ok"))
}

// toHandlerCases1712 is celeris.ToHandler over the cases: /<index>/<mode>.
func toHandlerCases1712(cases []fieldsCase1712) http.Handler {
	return celeris.ToHandler(func(c *celeris.Context) error {
		var idx int
		var mode string
		if _, err := fmt.Sscanf(c.Path(), "/%d/%s", &idx, &mode); err != nil || idx < 0 || idx >= len(cases) {
			return c.String(404, "no case")
		}
		return writeCase1712(c, cases, idx, mode)
	})
}

// h2Client1712 is an HTTP/2 client over a bare connection (TCP or TLS) that
// reads every frame as it is sent, GOAWAY included.
type h2Client1712 struct {
	t      *testing.T
	conn   net.Conn
	fr     *http2.Framer
	dec    *hpack.Decoder
	cur    *[]hpack.HeaderField
	goAway bool
}

func newH2Client1712(t *testing.T, conn net.Conn) *h2Client1712 {
	t.Helper()
	t.Cleanup(func() { _ = conn.Close() })
	c := &h2Client1712{t: t, conn: conn, fr: http2.NewFramer(conn, conn), cur: new([]hpack.HeaderField)}
	c.dec = hpack.NewDecoder(4096, func(f hpack.HeaderField) { *c.cur = append(*c.cur, f) })
	if _, err := io.WriteString(conn, http2.ClientPreface); err != nil {
		t.Fatalf("write preface: %v", err)
	}
	if err := c.fr.WriteSettings(); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	return c
}

func dialH2C1712(t *testing.T, addr string) *h2Client1712 {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return newH2Client1712(t, conn)
}

func dialH2TLS1712(t *testing.T, addr string) *h2Client1712 {
	t.Helper()
	d := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := tls.DialWithDialer(d, "tcp", addr, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}}) //nolint:gosec // a test server's own certificate
	if err != nil {
		t.Fatalf("tls dial: %v", err)
	}
	if p := conn.ConnectionState().NegotiatedProtocol; p != "h2" {
		_ = conn.Close()
		t.Fatalf("negotiated %q, want h2", p)
	}
	return newH2Client1712(t, conn)
}

func (c *h2Client1712) get(id uint32, path string) {
	c.t.Helper()
	var buf bytes.Buffer
	enc := hpack.NewEncoder(&buf)
	for _, kv := range [][2]string{{":method", "GET"}, {":scheme", "https"}, {":authority", "x"}, {":path", path}} {
		_ = enc.WriteField(hpack.HeaderField{Name: kv[0], Value: kv[1]})
	}
	if err := c.fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: buf.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
		c.t.Fatalf("write HEADERS on stream %d: %v", id, err)
	}
}

// read reads frames until stream id ends and returns its fields and body.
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

// checkFields1712: the forbidden fields are absent, the allowed ones arrive
// with the value the handler wrote, and nothing else comes but what the server
// adds (date, content-length).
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
	want := map[string]bool{":status": true, "content-type": true, "x-keep": true, "date": true, "content-length": true}
	// A streamed body may go without a length; when there is one it is the body's.
	if v := got["content-length"]; len(v) > 1 || len(v) == 1 && v[0] != "2" {
		t.Errorf("content-length = %q, want none or 2", v)
	}
	if v := got["x-keep"]; len(v) != 1 || v[0] != "1" {
		t.Errorf("x-keep = %q, want 1: an ordinary field is lost", v)
	}
	if v := got["content-type"]; len(v) != 1 || !strings.HasPrefix(v[0], "text/plain") {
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

// runH2Cases1712 sends every case in both modes, each on its own connection.
func runH2Cases1712(t *testing.T, cases []fieldsCase1712, dial func(*testing.T) *h2Client1712) {
	t.Helper()
	for i, tc := range cases {
		for _, mode := range modes1712 {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				c := dial(t)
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

// connectionCloseCases1712 is what a handler's own Connection: close looks like.
func connectionCloseCases1712() []fieldsCase1712 {
	return []fieldsCase1712{
		{name: "connection close", set: [][2]string{{"connection", "close"}}, absent: []string{"connection"}},
		{name: "Connection: Close", set: [][2]string{{"Connection", "Close"}}, absent: []string{"connection"}},
		{name: "close and a named field", set: [][2]string{{"connection", "close, x-hop"}, {"x-hop", "1"}}, absent: []string{"connection", "x-hop"}},
	}
}

// runCloseCases1712: over HTTP/2 a handler's Connection: close is left out like
// every connection field: the response arrives, no GOAWAY follows and the
// connection serves the next stream.
func runCloseCases1712(t *testing.T, dial func(*testing.T) *h2Client1712, cases []fieldsCase1712) {
	t.Helper()
	for i, tc := range cases {
		for _, mode := range modes1712 {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				c := dial(t)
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

// newH2CServer1712 is a net/http server that serves HTTP/2 without TLS (and
// HTTP/1) with h.
func newH2CServer1712(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// newH2TLSServer1712 is a net/http server with TLS that negotiates h2.
func newH2TLSServer1712(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestToHandlerH2CLeavesOutConnectionFields1712(t *testing.T) {
	cases := cases1712()
	srv := newH2CServer1712(t, toHandlerCases1712(cases))
	runH2Cases1712(t, cases, func(t *testing.T) *h2Client1712 { return dialH2C1712(t, srv.Listener.Addr().String()) })
}

func TestToHandlerTLSH2LeavesOutConnectionFields1712(t *testing.T) {
	cases := cases1712()
	srv := newH2TLSServer1712(t, toHandlerCases1712(cases))
	runH2Cases1712(t, cases, func(t *testing.T) *h2Client1712 { return dialH2TLS1712(t, srv.Listener.Addr().String()) })
}

func TestToHandlerH2HandlerConnectionCloseIsDropped1712(t *testing.T) {
	cases := connectionCloseCases1712()
	t.Run("h2c", func(t *testing.T) {
		srv := newH2CServer1712(t, toHandlerCases1712(cases))
		runCloseCases1712(t, func(t *testing.T) *h2Client1712 { return dialH2C1712(t, srv.Listener.Addr().String()) }, cases)
	})
	t.Run("tls", func(t *testing.T) {
		srv := newH2TLSServer1712(t, toHandlerCases1712(cases))
		runCloseCases1712(t, func(t *testing.T) *h2Client1712 { return dialH2TLS1712(t, srv.Listener.Addr().String()) }, cases)
	})
}

// startStd1712 starts a celeris server on the std engine (h2c: the engine has
// no TLS) with every case as /<index>/ctx and /<index>/stream.
func startStd1712(t *testing.T, cases []fieldsCase1712) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	s := celeris.New(celeris.Config{Addr: addr, Engine: celeris.Std, Protocol: celeris.Auto})
	for i := range cases {
		for _, mode := range modes1712 {
			s.GET(fmt.Sprintf("/%d/%s", i, mode), func(c *celeris.Context) error { return writeCase1712(c, cases, i, mode) })
		}
	}
	done := make(chan error, 1)
	go func() { done <- s.StartWithListener(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Errorf("Start did not return within 15s of Shutdown")
		}
	})
	// Ready when it answers.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			_ = conn.Close()
			return addr
		}
		if time.Now().After(deadline) {
			t.Fatal("the server did not listen within 10s")
		}
	}
}

// The std engine through the public API: Config{Engine: celeris.Std}.
func TestStdEngineH2CLeavesOutConnectionFields1712(t *testing.T) {
	cases := cases1712()
	addr := startStd1712(t, cases)
	runH2Cases1712(t, cases, func(t *testing.T) *h2Client1712 { return dialH2C1712(t, addr) })
}

func TestStdEngineH2CHandlerConnectionCloseIsDropped1712(t *testing.T) {
	cases := connectionCloseCases1712()
	addr := startStd1712(t, cases)
	runCloseCases1712(t, func(t *testing.T) *h2Client1712 { return dialH2C1712(t, addr) }, cases)
}

// head1712 sends one HTTP/1.1 GET with keep-alive and returns the sorted lines
// of the response head, in lower case (Date left out), and whether the server closed the
// connection after the response.
func head1712(t *testing.T, addr, path string) ([]string, bool) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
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
		lines = append(lines, low)
	}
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
	sort.Strings(lines)
	return lines, err == io.EOF
}

// HTTP/1 is as it was, for ToHandler and for the std engine: every field the
// handler writes reaches the client, as it does from a plain net/http server
// given the same fields, and a handler's own Connection: close ends the
// connection.
func TestHTTP1KeepsEveryResponseField1712(t *testing.T) {
	cases := append(cases1712(), fieldsCase1712{name: "connection close", set: [][2]string{{"connection", "close"}}})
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
	t.Cleanup(control.Close)
	toHandler := httptest.NewServer(toHandlerCases1712(cases))
	t.Cleanup(toHandler.Close)
	stdAddr := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		s := celeris.New(celeris.Config{Addr: addr, Engine: celeris.Std, Protocol: celeris.HTTP1})
		for i := range cases {
			s.GET(fmt.Sprintf("/%d/ctx", i), func(c *celeris.Context) error { return writeCase1712(c, cases, i, "ctx") })
		}
		done := make(chan error, 1)
		go func() { done <- s.StartWithListener(ln) }()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = s.Shutdown(ctx)
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Errorf("Start did not return within 15s of Shutdown")
			}
		})
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				_ = conn.Close()
				return addr
			}
			if time.Now().After(deadline) {
				t.Fatal("the server did not listen within 10s")
			}
		}
	}()
	servers := []struct{ name, addr string }{{"ToHandler", toHandler.Listener.Addr().String()}, {"std engine", stdAddr}}
	for i, tc := range cases {
		for _, srv := range servers {
			t.Run(srv.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				path := fmt.Sprintf("/%d/ctx", i)
				got, closed := head1712(t, srv.addr, path)
				want, wantClosed := head1712(t, control.Listener.Addr().String(), path)
				// head1712 lowercases the lines: celeris stores names in lower
				// case and net/http writes them canonical.
				if !slices.Equal(got, want) {
					t.Errorf("response head differs from net/http's for the same fields:\n got  %q\n want %q", got, want)
				}
				if closed != wantClosed {
					t.Errorf("connection closed after the response: %v, net/http: %v", closed, wantClosed)
				}
				low := strings.ToLower(strings.Join(got, "\n"))
				for _, f := range tc.set {
					if strings.EqualFold(f[0], "transfer-encoding") {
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
}
