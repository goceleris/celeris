package celeris

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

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
