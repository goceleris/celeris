package celeris

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ---- from kept_names_1811_test.go ----

// The native HTTP/1 writer takes a list of two headers that ends in
// content-length for a writer's own content-type and content-length, and reads
// the first one's value without its name (celeris#1811). No builder of a
// response with no body may hand it a list of the handler's that looks so: the
// header keeps its name.
func TestHandlerHeaderKeepsItsName1811(t *testing.T) {
	const v = "text/plain" // a value the writer knows by heart
	srv := New(Config{Engine: IOUring, AsyncHandlers: false})
	one := func(c *Context) { c.SetHeader("x-a", v) }
	two := func(c *Context) { one(c); c.SetHeader("content-length", "5") }
	handle := func(path string, h HandlerFunc) {
		srv.GET(path, h)
		srv.HEAD(path, h)
	}
	handle("/nocontent", func(c *Context) error { two(c); return c.NoContent(200) })
	handle("/nocontent404", func(c *Context) error { two(c); return c.NoContent(404) })
	handle("/nocontent304", func(c *Context) error { two(c); return c.NoContent(304) })
	handle("/buffered", func(c *Context) error {
		c.BufferResponse()
		two(c)
		if err := c.NoContent(202); err != nil {
			return err
		}
		return c.FlushResponse()
	})
	handle("/redirect", func(c *Context) error {
		c.SetHeader("location", "/first")
		c.SetHeader("content-length", "5")
		return c.Redirect(302, v)
	})
	handle("/silent", func(c *Context) error { one(c); return nil })
	handle("/silentlen", func(c *Context) error { two(c); return nil })
	handle("/closed", func(c *Context) error { one(c); return c.StreamWriter().Close() })
	handle("/flushed", func(c *Context) error { one(c); return c.StreamWriter().Flush() })
	// A closing response loses its Connection fields before the writer looks
	// at the shape of the list, so the header must be safe without them.
	handle("/closing-silent", func(c *Context) error { one(c); c.SetHeader("connection", "close"); return nil })
	handle("/closing-first", func(c *Context) error { c.SetHeader("connection", "close"); two(c); return c.NoContent(200) })
	handle("/closing-middle", func(c *Context) error {
		one(c)
		c.SetHeader("connection", "close")
		c.SetHeader("content-length", "5")
		return c.NoContent(404)
	})
	srv.POST("/only-post", func(*Context) error { return nil })
	adapter := &routerAdapter{server: srv}

	answer := func(method, path string) []string {
		var out bytes.Buffer
		state := conn.NewH1State()
		req := method + " " + path + " HTTP/1.1\r\nHost: x\r\n\r\n"
		// A response that says Connection: close ends the connection, which
		// ProcessH1 reports as an error once it has written it.
		if err := conn.ProcessH1(context.Background(), []byte(req), state, adapter, func(b []byte) { out.Write(b) }); err != nil && !strings.HasPrefix(path, "/closing") {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		conn.CloseH1(state)
		head, _, _ := strings.Cut(out.String(), "\r\n\r\n")
		return strings.Split(head, "\r\n")
	}

	for _, path := range []string{"/nocontent", "/nocontent404", "/nocontent304", "/buffered", "/redirect", "/silent", "/silentlen", "/closed", "/flushed", "/closing-silent", "/closing-first", "/closing-middle"} {
		for _, method := range []string{"GET", "HEAD"} {
			lines := answer(method, path)
			name := "x-a"
			if path == "/redirect" {
				name = "location"
			}
			if !slices.Contains(lines, name+": "+v) {
				t.Errorf("%s %s: no %q line, got %q", method, path, name+": "+v, lines)
			}
			// One content-length line, none on a chunked answer; a 304 may
			// have either count.
			want := 1
			if slices.Contains(lines, "transfer-encoding: chunked") {
				want = 0
			}
			if n := len(slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return !strings.HasPrefix(l, "content-length:") })); n != want && !strings.Contains(lines[0], "304") {
				t.Errorf("%s %s: %d content-length lines, want %d: %q", method, path, n, want, lines)
			}
			for _, l := range lines {
				if strings.HasPrefix(l, "content-type:") {
					t.Errorf("%s %s: a content-type the handler never set: %q", method, path, lines)
				}
			}
		}
	}
}

// TestOptionsAnswerKeepsItsOrder1811: the automatic OPTIONS answer has a
// header the writer reads by name already, and is sent as it was.
func TestOptionsAnswerKeepsItsOrder1811(t *testing.T) {
	srv := New(Config{Engine: IOUring, AsyncHandlers: false})
	srv.POST("/only-post", func(*Context) error { return nil })
	var out bytes.Buffer
	state := conn.NewH1State()
	if err := conn.ProcessH1(context.Background(), []byte("OPTIONS /only-post HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, func(b []byte) { out.Write(b) }); err != nil {
		t.Fatal(err)
	}
	conn.CloseH1(state)
	if got := out.String(); !strings.Contains(got, "\r\nallow: POST, OPTIONS\r\ncontent-length: 0\r\n") {
		t.Errorf("the OPTIONS answer changed: %q", got)
	}
}

// TestEmptyStreamHeadIsTheWires1811: a StreamWriter that only closed or
// flushed is answered with no body, and whether the declared length stays is
// decided by the request on the wire, not by a method a middleware set.
func TestEmptyStreamHeadIsTheWires1811(t *testing.T) {
	srv := New(Config{Engine: IOUring, AsyncHandlers: false})
	srv.Pre(func(c *Context) error {
		if c.Path() == "/get-as-head" {
			c.SetMethod("HEAD")
		} else if c.Path() == "/head-as-get" {
			c.SetMethod("GET")
		}
		return c.Next()
	})
	h := func(c *Context) error {
		c.SetHeader("content-length", "100000")
		return c.StreamWriter().Close()
	}
	for _, p := range []string{"/get-as-head", "/head-as-get"} {
		srv.GET(p, h)
		srv.HEAD(p, h)
	}
	adapter := &routerAdapter{server: srv}
	for _, tc := range []struct{ method, path, want string }{
		{"GET", "/get-as-head", "content-length: 0"},
		{"HEAD", "/head-as-get", "content-length: 100000"},
	} {
		var out bytes.Buffer
		state := conn.NewH1State()
		req := tc.method + " " + tc.path + " HTTP/1.1\r\nHost: x\r\n\r\n"
		if err := conn.ProcessH1(context.Background(), []byte(req), state, adapter, func(b []byte) { out.Write(b) }); err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		conn.CloseH1(state)
		if !strings.Contains(out.String(), "\r\n"+tc.want+"\r\n") {
			t.Errorf("%s %s: want %q, got %q", tc.method, tc.path, tc.want, out.String())
		}
	}
}

// ---- from merge_headers_1770_test.go ----

// celeris#1770 / #1772: the helper that merges the Context's response headers into
// the head of a StreamWriter (mergeStreamHeaders, contextHeaderAdded), tested
// directly, and the status guard of StreamWriter.WriteHeader.

func hs1770(kv ...string) [][2]string {
	out := make([][2]string, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, [2]string{kv[i], kv[i+1]})
	}
	return out
}

func TestMergeStreamHeaders1770(t *testing.T) {
	cases := []struct {
		name   string
		ctx    [][2]string
		caller [][2]string
		want   [][2]string
	}{
		{"both empty", nil, nil, nil},
		{"empty Context list returns the caller's", nil, hs1770("a", "1"), hs1770("a", "1")},
		{"empty caller list: the Context's", hs1770("a", "1", "b", "2"), nil, hs1770("a", "1", "b", "2")},
		{"disjoint: the caller's first", hs1770("x-mw", "m"), hs1770("content-type", "text/plain"), hs1770("content-type", "text/plain", "x-mw", "m")},
		{"the caller wins on a name", hs1770("x-mw", "context"), hs1770("x-mw", "caller"), hs1770("x-mw", "caller")},
		{"the caller wins whatever the case of either name", hs1770("X-MW", "context", "Cache-Control", "c"), hs1770("x-mw", "caller", "cache-control", "k"), hs1770("x-mw", "caller", "cache-control", "k")},
		{"set-cookie: both kept", hs1770("set-cookie", "a=1"), hs1770("set-cookie", "b=2"), hs1770("set-cookie", "b=2", "set-cookie", "a=1")},
		{"Set-Cookie mixed case: both kept", hs1770("Set-Cookie", "a=1"), hs1770("SET-COOKIE", "b=2"), hs1770("SET-COOKIE", "b=2", "Set-Cookie", "a=1")},
		{"set-cookie: the identical name and value is sent once", hs1770("set-cookie", "a=1", "set-cookie", "b=2"), hs1770("Set-Cookie", "a=1"), hs1770("Set-Cookie", "a=1", "set-cookie", "b=2")},
		{"vary: both kept", hs1770("vary", "Origin"), hs1770("vary", "Accept-Encoding"), hs1770("vary", "Accept-Encoding", "vary", "Origin")},
		{"VARY mixed case: the identical value is sent once", hs1770("VARY", "Origin"), hs1770("Vary", "Origin"), hs1770("Vary", "Origin")},
		{"a Context content-length never comes, any case", hs1770("Content-Length", "999", "content-length", "1", "x", "y"), hs1770("a", "1"), hs1770("a", "1", "x", "y")},
		{"a Context transfer-encoding never comes, any case", hs1770("TRANSFER-ENCODING", "chunked", "x", "y"), nil, hs1770("x", "y")},
		{"only dropped Context headers: the caller's slice", hs1770("content-length", "5", "Transfer-Encoding", "gzip"), hs1770("a", "1"), hs1770("a", "1")},
		{"a caller's content-length is the caller's (untouched here)", hs1770("x", "y"), hs1770("Content-Length", "5"), hs1770("Content-Length", "5", "x", "y")},
		{"empty values pass", hs1770("x-empty", "", "set-cookie", ""), hs1770("y-empty", ""), hs1770("y-empty", "", "x-empty", "", "set-cookie", "")},
		{"the identical empty cookie is sent once", hs1770("set-cookie", ""), hs1770("set-cookie", ""), hs1770("set-cookie", "")},
		{"a repeat in the Context's own list is kept", hs1770("vary", "A", "vary", "B"), hs1770("x", "y"), hs1770("x", "y", "vary", "A", "vary", "B")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctxBefore := append([][2]string(nil), tc.ctx...)
			callerBefore := append([][2]string(nil), tc.caller...)
			got := mergeStreamHeaders(tc.ctx, tc.caller)
			if len(got) == 0 && len(tc.want) == 0 {
				// both empty
			} else if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
			if !reflect.DeepEqual(tc.ctx, ctxBefore) {
				t.Errorf("the Context's slice was mutated: %v, was %v", tc.ctx, ctxBefore)
			}
			if !reflect.DeepEqual(tc.caller, callerBefore) {
				t.Errorf("the caller's slice was mutated: %v, was %v", tc.caller, callerBefore)
			}
			// What is returned and written to later must not alias a slice that is
			// then changed: a result that is a fresh slice shares no element with the
			// inputs.
			if len(got) > 0 && len(tc.caller) > 0 && unsafe.SliceData(got) != unsafe.SliceData(tc.caller) &&
				len(tc.ctx) > 0 && unsafe.SliceData(got) == unsafe.SliceData(tc.ctx) {
				t.Errorf("the result aliases the Context's slice although the caller had headers")
			}
		})
	}
}

// The slices that are returned as they are: no copy, no allocation.
func TestMergeStreamHeadersNoCopy1770(t *testing.T) {
	ctx := hs1770("x-mw", "m", "set-cookie", "a=1", "vary", "Origin")
	// The caller passes the Context's own slice (the documented pattern
	// WriteHeader(code, c.ResponseHeaders())): the caller's slice is returned, and
	// nothing is allocated.
	if got := mergeStreamHeaders(ctx, ctx); unsafe.SliceData(got) != unsafe.SliceData(ctx) || len(got) != len(ctx) {
		t.Errorf("the caller's own slice was not returned as is: %v", got)
	}
	if n := testing.AllocsPerRun(100, func() { _ = mergeStreamHeaders(ctx, ctx) }); n != 0 {
		t.Errorf("the documented pattern allocates %v times, want 0", n)
	}
	// No caller headers and nothing dropped: the Context's slice itself, no
	// allocation.
	if got := mergeStreamHeaders(ctx, nil); unsafe.SliceData(got) != unsafe.SliceData(ctx) || len(got) != len(ctx) {
		t.Errorf("the Context's slice was not returned for an empty caller list: %v", got)
	}
	if n := testing.AllocsPerRun(100, func() { _ = mergeStreamHeaders(ctx, nil) }); n != 0 {
		t.Errorf("an empty caller list allocates %v times, want 0", n)
	}
	// An empty Context list: the caller's slice, no allocation.
	caller := hs1770("a", "1")
	if got := mergeStreamHeaders(nil, caller); unsafe.SliceData(got) != unsafe.SliceData(caller) {
		t.Errorf("the caller's slice was not returned for an empty Context list")
	}
	if n := testing.AllocsPerRun(100, func() { _ = mergeStreamHeaders(nil, caller) }); n != 0 {
		t.Errorf("an empty Context list allocates %v times, want 0", n)
	}
	// A real merge: one fresh slice, once.
	if n := testing.AllocsPerRun(100, func() { _ = mergeStreamHeaders(ctx, caller) }); n != 1 {
		t.Errorf("a merge allocates %v times, want 1", n)
	}
}

func TestContextHeaderAdded1770(t *testing.T) {
	cases := []struct {
		name   string
		h      [2]string
		caller [][2]string
		want   bool
	}{
		{"plain, no caller", [2]string{"x-mw", "m"}, nil, true},
		{"content-length", [2]string{"content-length", "5"}, nil, false},
		{"Content-Length mixed", [2]string{"Content-Length", "5"}, nil, false},
		{"TRANSFER-ENCODING", [2]string{"TRANSFER-ENCODING", "chunked"}, nil, false},
		{"the caller has the name", [2]string{"x-mw", "m"}, hs1770("X-MW", "c"), false},
		{"the caller has a longer name", [2]string{"x-mw", "m"}, hs1770("x-mw-2", "c"), true},
		{"set-cookie, other value", [2]string{"set-cookie", "a=1"}, hs1770("set-cookie", "b=2"), true},
		{"set-cookie, identical", [2]string{"Set-Cookie", "a=1"}, hs1770("SET-COOKIE", "a=1"), false},
		{"set-cookie, identical among others", [2]string{"set-cookie", "a=1"}, hs1770("set-cookie", "b=2", "set-cookie", "a=1"), false},
		{"vary, other value", [2]string{"vary", "Origin"}, hs1770("vary", "Accept-Encoding"), true},
		{"VARY, identical", [2]string{"VARY", "Origin"}, hs1770("vary", "Origin"), false},
		{"empty value, name unseen", [2]string{"x", ""}, hs1770("y", ""), true},
		{"empty cookie value, identical", [2]string{"set-cookie", ""}, hs1770("set-cookie", ""), false},
	}
	for _, tc := range cases {
		if got := contextHeaderAdded(tc.h, tc.caller); got != tc.want {
			t.Errorf("%s: contextHeaderAdded(%v, %v) = %v, want %v", tc.name, tc.h, tc.caller, got, tc.want)
		}
	}
}

// headRec1770 records the headers the engine is given for each head.
type headRec1770 struct {
	recordingStreamer835
	heads []recordedHead1770
}

type recordedHead1770 struct {
	status  int
	headers [][2]string
}

func (r *headRec1770) WriteHeader(s *stream.Stream, status int, headers [][2]string) error {
	r.heads = append(r.heads, recordedHead1770{status, append([][2]string(nil), headers...)})
	return r.recordingStreamer835.WriteHeader(s, status, headers)
}

// WriteHeader's merge: an interim (1xx) head gets only the caller's headers; a final
// head gets the caller's and the Context's; the implicit head gets the Context's;
// the Context's own slice is not changed.
func TestWriteHeaderMergeAndStatusGuard1770(t *testing.T) {
	rec := &headRec1770{}
	s := newKeptStream(&rec.recordingStreamer835)
	s.ResponseWriter = rec
	defer s.Release()
	c := acquireContext(s)
	c.SetHeader("x-mw", "m")
	c.SetHeader("content-length", "999")
	c.AddHeader("set-cookie", "a=1")
	ctxBefore := append([][2]string(nil), c.respHeaders...)
	sw := c.StreamWriter()
	if err := sw.WriteHeader(103, hs1770("link", "</a.css>")); err != nil {
		t.Fatal(err)
	}
	if err := sw.WriteHeader(200, hs1770("content-type", "text/plain", "set-cookie", "a=1")); err != nil {
		t.Fatal(err)
	}
	if len(rec.heads) != 2 {
		t.Fatalf("%d heads reached the engine, want 2: %v", len(rec.heads), rec.heads)
	}
	if want := hs1770("link", "</a.css>"); !reflect.DeepEqual(rec.heads[0].headers, want) {
		t.Errorf("the 103 head got %v, want only the caller's %v", rec.heads[0].headers, want)
	}
	// The 200: the caller's two, then the Context's x-mw (its content-length never,
	// its set-cookie a=1 identical to the caller's: once).
	if want := hs1770("content-type", "text/plain", "set-cookie", "a=1", "x-mw", "m"); !reflect.DeepEqual(rec.heads[1].headers, want) {
		t.Errorf("the 200 head got %v, want %v", rec.heads[1].headers, want)
	}
	if !reflect.DeepEqual(c.respHeaders, ctxBefore) {
		t.Errorf("c.respHeaders was changed: %v, was %v", c.respHeaders, ctxBefore)
	}
	releaseContext(c)

	// The implicit head: the Context's headers, no content-length.
	rec2 := &headRec1770{}
	s2 := newKeptStream(&rec2.recordingStreamer835)
	s2.ResponseWriter = rec2
	defer s2.Release()
	c2 := acquireContext(s2)
	c2.SetHeader("x-mw", "m")
	c2.SetHeader("content-length", "999")
	sw2 := c2.StreamWriter()
	if _, err := sw2.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if len(rec2.heads) != 1 || rec2.heads[0].status != 200 || !reflect.DeepEqual(rec2.heads[0].headers, hs1770("x-mw", "m")) {
		t.Errorf("the implicit head: %v, want one 200 with x-mw only", rec2.heads)
	}
	releaseContext(c2)
}

// ---- from negotiate_vary_912_test.go ----

// varyValues returns the response's Vary header lines.
func varyValues(c *Context) []string {
	var out []string
	for _, h := range c.respHeaders {
		if h[0] == "vary" {
			out = append(out, h[1])
		}
	}
	return out
}

// TestNegotiationNamesItsHeaderInVary912: celeris#912's family. Respond and
// Negotiate choose the representation from Accept, and AcceptsEncodings and
// AcceptsLanguages from Accept-Encoding and Accept-Language, but none said
// so in Vary. A shared cache, or middleware/singleflight (whose default key
// leaves Accept out and which compares the headers a response names in Vary
// before it hands a waiter the leader's response), then gave a client that
// asked for XML another client's JSON. Each now adds its header to Vary,
// once, whatever the request sent, the header absent included.
func TestNegotiationNamesItsHeaderInVary912(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reqHdrs [][2]string
		preset  [][2]string // response headers set before the call
		call    func(c *Context)
		want    []string
	}{
		{"Negotiate", [][2]string{{"accept", "application/xml"}}, nil,
			func(c *Context) { c.Negotiate("application/json", "application/xml") }, []string{"Accept"}},
		{"Negotiate without Accept", nil, nil,
			func(c *Context) { c.Negotiate("application/json", "application/xml") }, []string{"Accept"}},
		{"Respond", [][2]string{{"accept", "application/xml"}}, nil,
			func(c *Context) { _ = c.Respond(200, map[string]string{"k": "v"}) }, []string{"Accept"}},
		{"AcceptsEncodings", [][2]string{{"accept-encoding", "gzip"}}, nil,
			func(c *Context) { c.AcceptsEncodings("br", "gzip") }, []string{"Accept-Encoding"}},
		{"AcceptsLanguages", [][2]string{{"accept-language", "de"}}, nil,
			func(c *Context) { c.AcceptsLanguages("en", "de") }, []string{"Accept-Language"}},
		{"twice", [][2]string{{"accept", "application/xml"}}, nil,
			func(c *Context) { c.Negotiate("application/json"); c.Negotiate("application/xml") }, []string{"Accept"}},
		{"kept beside another Vary", [][2]string{{"accept", "application/xml"}}, [][2]string{{"vary", "Origin"}},
			func(c *Context) { c.Negotiate("application/json") }, []string{"Origin", "Accept"}},
		{"already listed", [][2]string{{"accept", "application/xml"}}, [][2]string{{"vary", "Origin, accept"}},
			func(c *Context) { c.Negotiate("application/json") }, []string{"Origin, accept"}},
		{"Vary *", [][2]string{{"accept", "application/xml"}}, [][2]string{{"vary", "*"}},
			func(c *Context) { c.Negotiate("application/json") }, []string{"*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/doc")
			defer s.Release()
			s.Headers = append(s.Headers, tc.reqHdrs...)
			c := acquireContext(s)
			defer releaseContext(c)
			for _, h := range tc.preset {
				c.AddHeader(h[0], h[1])
			}
			tc.call(c)
			if got := varyValues(c); strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("Vary lines %q, want %q", got, tc.want)
			}
		})
	}
}

// ---- from negotiate_wildcard_888_test.go ----

// celeris#888 items 44, 45 and 40, through the Context methods that use
// internal/negotiate: a "*" entry stands only for what the header does not
// list (RFC 9110 12.5.3), and the weight's name is case-insensitive.
func TestAcceptsEncodingsWildcardAndWeightName888(t *testing.T) {
	for _, tc := range []struct {
		ae     string
		offers []string
		want   string
	}{
		{"gzip, *;q=0", []string{"br", "gzip"}, "gzip"},
		{"br, *;q=0", []string{"gzip", "br"}, "br"},
		{"*;q=0, gzip", []string{"gzip", "br"}, "gzip"},
		{"gzip;q=1.0, identity; q=0.5, *;q=0", []string{"gzip", "br", "identity"}, "gzip"},
		{"gzip;q=1.0, identity; q=0.5, *;q=0", []string{"br", "zstd"}, ""},
		{"gzip;q=1.0, identity; q=0.5, *;q=0", []string{"identity"}, "identity"},
		{"*;q=0", []string{"gzip", "br"}, ""},
		{"gzip;q=0, *", []string{"gzip", "br"}, "br"},
		{"br;Q=0, gzip", []string{"br", "gzip"}, "gzip"},
		{"gzip;Q=0", []string{"gzip"}, ""},
		{"gzip, br;q=0.8", []string{"br", "gzip"}, "gzip"},
		// Equal q-values: the entry that gives the q-value decides, the
		// earliest in the header, whatever its specificity (as on main).
		{"*, gzip", []string{"gzip", "br"}, "gzip"},
		{"*, gzip", []string{"br", "gzip"}, "br"},
		{"*;q=0.1, gzip, br", []string{"br", "gzip"}, "gzip"},
	} {
		s, _ := newTestStream("GET", "/test")
		s.Headers = append(s.Headers, [2]string{"accept-encoding", tc.ae})
		c := acquireContext(s)
		if got := c.AcceptsEncodings(tc.offers...); got != tc.want {
			t.Errorf("AcceptsEncodings(%q) with Accept-Encoding %q = %q, want %q", tc.offers, tc.ae, got, tc.want)
		}
		releaseContext(c)
		s.Release()
	}
}

func TestNegotiateMostSpecificRange888(t *testing.T) {
	for _, tc := range []struct {
		accept string
		offers []string
		want   string
	}{
		{"*/*;q=0, text/html", []string{"application/json", "text/html"}, "text/html"},
		{"text/*;q=0, text/html", []string{"text/plain", "text/html"}, "text/html"},
		{"text/html;q=0, text/*", []string{"text/html", "text/plain"}, "text/plain"},
		{"text/*;q=0.1, */*;q=0.9", []string{"text/html", "application/json"}, "application/json"},
		{"application/json;Q=0, */*", []string{"application/json", "application/xml"}, "application/xml"},
		// Equal q-values with a wildcard first: the named entry's offer
		// stays first in line (as on main), not the ones only "*/*" reaches.
		{"*/*, application/json", []string{"application/json", "application/xml", "text/plain"}, "application/json"},
		{"text/*, text/html", []string{"text/html", "text/plain"}, "text/html"},
	} {
		s, _ := newTestStream("GET", "/test")
		s.Headers = append(s.Headers, [2]string{"accept", tc.accept})
		c := acquireContext(s)
		if got := c.Negotiate(tc.offers...); got != tc.want {
			t.Errorf("Negotiate(%q) with Accept %q = %q, want %q", tc.offers, tc.accept, got, tc.want)
		}
		releaseContext(c)
		s.Release()
	}
}

func TestAcceptsLanguagesWildcard888(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	s.Headers = append(s.Headers, [2]string{"accept-language", "*;q=0, en"})
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	if got := c.AcceptsLanguages("fr", "en"); got != "en" {
		t.Errorf("AcceptsLanguages with %q = %q, want en", "*;q=0, en", got)
	}
}

// Context.Respond offers json, xml and text/plain: "*/*, application/json"
// ties all three at q=1 and the entry that gives the q-value, the earliest in
// the header, is the same one for all of them, so the first offer (json) wins,
// as it did before the most specific entry decided the weight.
func TestRespondWildcardFirstServesJSON888(t *testing.T) {
	for _, accept := range []string{"*/*, application/json", "*/*;q=0.8, application/json;q=0.8", "*, application/json"} {
		s, rw := newTestStream("GET", "/test")
		s.Headers = append(s.Headers, [2]string{"accept", accept})
		c := acquireContext(s)
		if err := c.Respond(200, respondItem888{"v"}); err != nil {
			t.Fatal(err)
		}
		var ct string
		for _, h := range rw.headers {
			if h[0] == "content-type" {
				ct = h[1]
			}
		}
		if ct != "application/json" {
			t.Errorf("Respond with Accept %q: content-type %q, want application/json", accept, ct)
		}
		releaseContext(c)
		s.Release()
	}
}

type respondItem888 struct{ K string }

// ---- from raw_setters_1777_test.go ----

// celeris#1777: the "raw" rows of the h2 field-name cell are meaningful only if the
// Context really holds a MIXED-CASE name after SetHeaderTrust and SetResponseHeaders
// (SetHeader and AddHeader lowercase); and the merge, given such a Context name and
// the same name in another case from the caller, sends one header (the caller's).
func TestRawSettersKeepMixedCase1777(t *testing.T) {
	rec := &recordingStreamer835{}
	s := newKeptStream(rec)
	defer s.Release()
	c := acquireContext(s)
	c.SetHeader("X-Lowered", "1")
	c.SetHeaderTrust("X-Trust-Mixed", "2")
	has := func(name string) bool {
		for _, h := range c.respHeaders {
			if h[0] == name {
				return true
			}
		}
		return false
	}
	if has("X-Lowered") || !has("x-lowered") {
		t.Errorf("SetHeader did not lowercase: %v", c.respHeaders)
	}
	if !has("X-Trust-Mixed") {
		t.Errorf("SetHeaderTrust lowercased its key: %v", c.respHeaders)
	}
	c.SetResponseHeaders([][2]string{{"X-Raw-Mixed", "3"}})
	if !has("X-Raw-Mixed") {
		t.Errorf("SetResponseHeaders lowercased a key: %v", c.respHeaders)
	}
	// The merge: the Context's mixed-case name against the caller's lowercase one.
	got := mergeStreamHeaders(c.respHeaders, hs1770("x-raw-mixed", "caller"))
	if len(got) != 1 || got[0] != [2]string{"x-raw-mixed", "caller"} {
		t.Errorf("merge: %v, want the caller's header alone", got)
	}
	releaseContext(c)
}

// ---- from set_header_one_value_test.go ----

// SetHeader and SetHeaderTrust are documented to replace any existing value of
// the key: whatever the response held for it (one value, or several that
// AddHeader appended) is one value afterwards, in the place of the first, with
// the other headers in their order. Before, only the first match was replaced
// and a later AddHeader value of the same key still went out.

type setter func(c *Context, k, v string)

var setters = map[string]setter{
	"SetHeader":      func(c *Context, k, v string) { c.SetHeader(k, v) },
	"SetHeaderTrust": func(c *Context, k, v string) { c.SetHeaderTrust(k, v) },
}

func TestSetHeaderLeavesOneValue(t *testing.T) {
	type kv = [2]string
	cases := []struct {
		name string
		have []kv
		want []kv
	}{
		{"absent is appended", []kv{{"x-b", "1"}}, []kv{{"x-b", "1"}, {"x-a", "9"}}},
		{"empty list", nil, []kv{{"x-a", "9"}}},
		{"present once is replaced in place", []kv{{"x-b", "1"}, {"x-a", "1"}, {"x-c", "2"}}, []kv{{"x-b", "1"}, {"x-a", "9"}, {"x-c", "2"}}},
		{"present once, first", []kv{{"x-a", "1"}, {"x-b", "1"}}, []kv{{"x-a", "9"}, {"x-b", "1"}}},
		{"present once, last", []kv{{"x-b", "1"}, {"x-a", "1"}}, []kv{{"x-b", "1"}, {"x-a", "9"}}},
		{"duplicate at the end", []kv{{"x-a", "1"}, {"x-b", "1"}, {"x-a", "2"}}, []kv{{"x-a", "9"}, {"x-b", "1"}}},
		{"duplicates adjacent", []kv{{"x-a", "1"}, {"x-a", "2"}, {"x-a", "3"}}, []kv{{"x-a", "9"}}},
		{"duplicates in the middle", []kv{{"x-b", "1"}, {"x-a", "1"}, {"x-c", "2"}, {"x-a", "2"}, {"x-d", "3"}, {"x-a", "3"}, {"x-e", "4"}}, []kv{{"x-b", "1"}, {"x-a", "9"}, {"x-c", "2"}, {"x-d", "3"}, {"x-e", "4"}}},
		{"duplicates of another key are kept", []kv{{"x-a", "1"}, {"x-b", "1"}, {"x-b", "2"}, {"x-a", "2"}}, []kv{{"x-a", "9"}, {"x-b", "1"}, {"x-b", "2"}}},
	}
	for name, set := range setters {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				s, _ := newTestStream("GET", "/")
				defer s.Release()
				c := acquireContext(s)
				defer releaseContext(c)

				for _, h := range tc.have {
					c.AppendRespHeader(h[0], h[1])
				}
				set(c, "x-a", "9")
				if !slices.Equal(c.respHeaders, tc.want) {
					t.Fatalf("headers = %v, want %v", c.respHeaders, tc.want)
				}
				// The slots past the new end hold nothing: reset clears up to
				// len only, so a stale copy would pin whatever its strings
				// reference (a request buffer, on the native engines).
				full := c.respHeaders[:cap(c.respHeaders)]
				for i := len(c.respHeaders); i < len(tc.have); i++ {
					if full[i] != ([2]string{}) {
						t.Fatalf("slot %d past the end holds %v, want it cleared", i, full[i])
					}
				}
			})
		}
	}
}

// TestSetHeaderOnAddedValues is the reported case through the public methods:
// two AddHeader values and a SetHeader leave one.
func TestSetHeaderOnAddedValues(t *testing.T) {
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)

			c.AddHeader("x-a", "1")
			c.AddHeader("x-a", "2")
			set(c, "x-a", "3")
			if want := [][2]string{{"x-a", "3"}}; !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers = %v, want %v", c.respHeaders, want)
			}
		})
	}
}

// TestAddHeaderAfterSetHeaderStillAppends: the one value is not a lock; a
// later AddHeader adds a second one, and a later set makes it one again.
func TestAddHeaderAfterSetHeaderStillAppends(t *testing.T) {
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)

			c.AddHeader("x-a", "1")
			set(c, "x-a", "2")
			c.AddHeader("x-a", "3")
			c.AddHeader("x-a", "4")
			if want := [][2]string{{"x-a", "2"}, {"x-a", "3"}, {"x-a", "4"}}; !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers = %v, want %v", c.respHeaders, want)
			}
			set(c, "x-a", "5")
			if want := [][2]string{{"x-a", "5"}}; !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers after the second set = %v, want %v", c.respHeaders, want)
			}
		})
	}
}

// TestSetHeaderSanitisedKeyReplacesLaterValues: SetHeader sanitises the key
// (lowercase, CR LF NUL stripped) before it looks for the key, so a mixed-case
// or CRLF-carrying key reaches the same entries AddHeader stored.
func TestSetHeaderSanitisedKeyReplacesLaterValues(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	c.AddHeader("X-A", "1")
	c.AddHeader("x-b", "b")
	c.AddHeader("x-\r\na", "2")
	c.SetHeader("X-A", "ok\r\nx-extra: 1")
	want := [][2]string{{"x-a", "okx-extra: 1"}, {"x-b", "b"}}
	if !slices.Equal(c.respHeaders, want) {
		t.Fatalf("headers = %v, want %v", c.respHeaders, want)
	}
}

// TestDelRespHeaderRemovesEveryValue: delRespHeader (the 416 path drops
// content-encoding with it) takes out every value of the key, not the first.
func TestDelRespHeaderRemovesEveryValue(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	c.AddHeader("content-encoding", "gzip")
	c.AddHeader("x-b", "b")
	c.AddHeader("content-encoding", "br")
	c.AddHeader("x-c", "c")
	c.delRespHeader("content-encoding")
	want := [][2]string{{"x-b", "b"}, {"x-c", "c"}}
	if !slices.Equal(c.respHeaders, want) {
		t.Fatalf("headers = %v, want %v", c.respHeaders, want)
	}
	for i := len(want); i < 4; i++ {
		if got := c.respHeaders[:4][i]; got != ([2]string{}) {
			t.Fatalf("slot %d past the end holds %v, want it cleared", i, got)
		}
	}
}

// BenchmarkSetHeaderPosition is SetHeader and SetHeaderTrust on a list of n
// headers for a key that is first in the list, last in it, or not there (the
// append case: the list is cut back to n after each call). "once" is a list
// built by the setters (a key set once, no AddHeader: the common case); "flagged"
// is the same list with its last header added by AddHeader, so the list is
// marked as possibly holding a duplicate, though it holds none. The code builds
// the lists through public methods only, so the same file measures main.
func BenchmarkSetHeaderPosition(b *testing.B) {
	keys := []string{"x-h00", "x-h01", "x-h02", "x-h03", "x-h04", "x-h05", "x-h06", "x-h07", "x-h08", "x-h09", "x-h10", "x-h11"}
	for _, n := range []int{4, 12} {
		for _, list := range []string{"once", "flagged"} {
			for _, pos := range []string{"first", "last", "absent"} {
				for _, name := range []string{"SetHeader", "SetHeaderTrust"} {
					set := setters[name]
					b.Run(name+"/"+list+"/"+pos+"/"+itoa(n), func(b *testing.B) {
						s, _ := newTestStream("GET", "/")
						defer s.Release()
						c := acquireContext(s)
						defer releaseContext(c)

						for _, k := range keys[:n-1] {
							c.SetHeader(k, "v")
						}
						if list == "flagged" {
							c.AddHeader(keys[n-1], "v")
						} else {
							c.SetHeader(keys[n-1], "v")
						}
						key := keys[0]
						switch pos {
						case "last":
							key = keys[n-1]
						case "absent":
							key = "x-absent"
						}
						b.ReportAllocs()
						for b.Loop() {
							c.respHeaders = c.respHeaders[:n]
							set(c, key, "w")
						}
					})
				}
			}
		}
	}
}

// respMulti marks a list that may hold a duplicate, and only such a list takes
// the slow way after the first match. Each way a duplicate can enter the list
// sets it, and a set then leaves one value.
func TestSetHeaderAfterEachWayInWhichADuplicateEnters(t *testing.T) {
	enter := map[string]func(c *Context){
		"AddHeader": func(c *Context) {
			c.AddHeader("x-a", "1")
			c.AddHeader("x-b", "b")
			c.AddHeader("x-a", "2")
		},
		"AppendRespHeader": func(c *Context) {
			c.AppendRespHeader("x-a", "1")
			c.AppendRespHeader("x-b", "b")
			c.AppendRespHeader("x-a", "2")
		},
		"SetResponseHeaders": func(c *Context) {
			c.SetResponseHeaders([][2]string{{"x-a", "1"}, {"x-b", "b"}, {"x-a", "2"}})
		},
		"SetResponseHeaders over a set list": func(c *Context) {
			c.SetHeader("x-z", "z")
			c.SetResponseHeaders([][2]string{{"x-a", "1"}, {"x-b", "b"}, {"x-a", "2"}})
		},
		"varyOn": func(c *Context) {
			c.SetHeader("vary", "accept-encoding")
			c.SetHeader("x-b", "b")
			c.varyOn("origin")
		},
	}
	for way, add := range enter {
		for name, set := range setters {
			t.Run(way+"/"+name, func(t *testing.T) {
				s, _ := newTestStream("GET", "/")
				defer s.Release()
				c := acquireContext(s)
				defer releaseContext(c)

				add(c)
				if !c.respMulti {
					t.Fatal("respMulti is not set after a duplicate entered the list")
				}
				key := "x-a"
				if way == "varyOn" {
					key = "vary"
				}
				set(c, key, "9")
				n := 0
				for _, h := range c.respHeaders {
					if h[0] == key {
						n++
						if h[1] != "9" {
							t.Fatalf("%s = %q, want 9", key, h[1])
						}
					}
				}
				if n != 1 {
					t.Fatalf("%d entries for %s after the set, want 1: %v", n, key, c.respHeaders)
				}
			})
		}
	}
}

// A list built only by the setters never holds a duplicate, so it is not marked,
// and a set that finds its key leaves the list as it is apart from the value.
func TestSetHeaderOnListBuiltBySettersIsNotMarked(t *testing.T) {
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)

			c.SetHeader("x-a", "1")
			c.SetHeaderTrust("x-b", "b")
			c.SetHeader("x-c", "c")
			set(c, "x-a", "2")
			set(c, "x-b", "3")
			set(c, "x-c", "4")
			if c.respMulti {
				t.Fatal("respMulti set by the setters")
			}
			want := [][2]string{{"x-a", "2"}, {"x-b", "3"}, {"x-c", "4"}}
			if !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers = %v, want %v", c.respHeaders, want)
			}
		})
	}
}

// A different key added by AddHeader marks the list; the set that follows finds
// no duplicate and changes nothing but the value.
func TestSetHeaderAfterAddOfAnotherKey(t *testing.T) {
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)

			c.SetHeader("x-a", "1")
			c.SetHeader("x-b", "b")
			c.AddHeader("x-c", "c")
			set(c, "x-a", "2")
			want := [][2]string{{"x-a", "2"}, {"x-b", "b"}, {"x-c", "c"}}
			if !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers = %v, want %v", c.respHeaders, want)
			}
		})
	}
}

// reset clears the mark: a pooled Context that held a duplicate in one request
// does not carry the slow way into the next, and a duplicate added in the next
// request marks it again.
func TestRespMultiClearedOnReset(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	c.AddHeader("x-a", "1")
	if !c.respMulti {
		t.Fatal("AddHeader did not mark the list")
	}
	c.reset()
	if c.respMulti {
		t.Fatal("reset left the mark")
	}
	c.AddHeader("x-a", "1")
	c.AddHeader("x-a", "2")
	c.SetHeader("x-a", "3")
	if want := [][2]string{{"x-a", "3"}}; !slices.Equal(c.respHeaders, want) {
		t.Fatalf("headers after reuse = %v, want %v", c.respHeaders, want)
	}
}
