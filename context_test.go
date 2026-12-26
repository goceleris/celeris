package celeris

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
	"unsafe"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/testhooks"
)

// ---- from context_copy_1575_test.go ----

// copy1575Buf builds a request whose every string is a view of one byte slice,
// as the native engines' receive buffer is, and returns the slice with the
// views' text.
type copy1575Buf struct {
	buf []byte
}

func (b *copy1575Buf) view(s string) string {
	start := len(b.buf)
	b.buf = append(b.buf, s...)
	return unsafe.String(&b.buf[start], len(s))
}

type copy1575User struct{ Name string }

// copy1575Context acquires an HTTP/1 Context whose method, path, query, headers,
// params and stored strings all point into one buffer, and returns the
// Context, the buffer and its stream.
func copy1575Context(t *testing.T) (*Context, *copy1575Buf, *stream.Stream, *copy1575User) {
	t.Helper()
	b := &copy1575Buf{buf: make([]byte, 0, 4096)}
	s := stream.NewH1Stream(1)
	s.Method = b.view("GET")
	s.Path = b.view("/users/42/files?q=one&q=two&k=v%21")
	s.Authority = b.view("example.test:8080")
	s.RemoteAddr = b.view("10.1.2.3:5555")
	s.Headers = [][2]string{
		{b.view("x-trace"), b.view("abc123")},
		{b.view("x-multi"), b.view("first")},
		{b.view("x-multi"), b.view("second")},
		{b.view("cookie"), b.view("sid=s1; theme=dark")},
	}
	s.ResponseWriter = &mockResponseWriter{}
	c := acquireContext(s)
	c.fullPath = "/users/:id/files"
	addTestParam(c, b.view("id"), b.view("42"))
	user := &copy1575User{Name: "ann"}
	c.Set(b.view("token"), b.view("tok-from-header"))
	c.Set("user", user)
	c.Set("n", 7)
	c.SetString(b.view("tenant"), b.view("acme"))
	c.SetString("token", "shadowed-by-Set")
	c.SetRequestID(b.view("req-77"))
	return c, b, s, user
}

// celeris#1575: a Copy holds the request's values exactly, and none of its
// strings points into the buffer the request was read from: once that buffer is
// overwritten (the connection's next request), the copy still reads request 1.
func TestCopyHoldsTheRequestsValuesNotTheBuffer1575(t *testing.T) {
	c, b, s, user := copy1575Context(t)
	defer s.Release()
	defer releaseContext(c)

	r := c.Copy()
	want := map[string]string{
		"Method":      "GET",
		"Path":        "/users/42/files",
		"FullPath":    "/users/:id/files",
		"RawQuery":    "q=one&q=two&k=v%21",
		"Query q":     "one",
		"Query k":     "v!",
		"Param id":    "42",
		"Header":      "abc123",
		"Header uc":   "abc123",
		"Header mult": "first",
		"RequestID":   "req-77",
		"ClientIP":    "10.1.2.3",
		"Scheme":      "http",
		"Host":        "example.test:8080",
	}
	read := func() map[string]string {
		return map[string]string{
			"Method":      r.Method(),
			"Path":        r.Path(),
			"FullPath":    r.FullPath(),
			"RawQuery":    r.RawQuery(),
			"Query q":     r.Query("q"),
			"Query k":     r.Query("k"),
			"Param id":    r.Param("id"),
			"Header":      r.Header("x-trace"),
			"Header uc":   r.Header("X-Trace"),
			"Header mult": r.Header("x-multi"),
			"RequestID":   r.RequestID(),
			"ClientIP":    r.ClientIP(),
			"Scheme":      r.Scheme(),
			"Host":        r.Host(),
		}
	}
	check := func(when string) {
		t.Helper()
		for k, v := range read() {
			if v != want[k] {
				t.Errorf("%s: %s = %q, want %q", when, k, v, want[k])
			}
		}
		if got := r.QueryValues("q"); !slices.Equal(got, []string{"one", "two"}) {
			t.Errorf("%s: QueryValues(q) = %q", when, got)
		}
		if v, err := r.Cookie("theme"); err != nil || v != "dark" {
			t.Errorf("%s: Cookie(theme) = %q, %v", when, v, err)
		}
		if _, err := r.Cookie("absent"); !errors.Is(err, ErrNoCookie) {
			t.Errorf("%s: Cookie(absent) error = %v, want ErrNoCookie", when, err)
		}
		// Get keeps Context.Get's precedence: Set, then SetString, then
		// SetRequestID.
		for k, v := range map[string]any{"token": "tok-from-header", "tenant": "acme", "n": 7, RequestIDKey: "req-77"} {
			if got, ok := r.Get(k); !ok || got != v {
				t.Errorf("%s: Get(%q) = %v, %v; want %v", when, k, got, ok, v)
			}
		}
		if got, _ := r.Get("user"); got != user {
			t.Errorf("%s: Get(user) = %v, want the stored pointer itself (a shallow copy)", when, got)
		}
		if n := len(r.Keys()); n != 5 {
			t.Errorf("%s: len(Keys()) = %d, want 5", when, n)
		}
		if p := r.Params(); len(p) != 1 || p[0] != (Param{Key: "id", Value: "42"}) {
			t.Errorf("%s: Params() = %v", when, p)
		}
	}
	check("before the buffer is reused")

	// The next request's bytes over the same buffer.
	for i := range b.buf {
		b.buf[i] = 'Z'
	}
	check("after the buffer was overwritten")

	// No string of the copy points into the buffer; all of them lie in one
	// allocation of the copy's own, no larger than their total length.
	strs := copy1575Strings(r)
	bufLo := uintptr(unsafe.Pointer(unsafe.SliceData(b.buf)))
	bufHi := bufLo + uintptr(cap(b.buf))
	lo, hi, total := ^uintptr(0), uintptr(0), 0
	for _, s := range strs {
		if s == "" {
			continue
		}
		p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		if p >= bufLo && p < bufHi {
			t.Errorf("the copy's %q points into the request's buffer", s)
		}
		lo, hi = min(lo, p), max(hi, p+uintptr(len(s)))
		total += len(s)
	}
	if hi-lo > uintptr(total) {
		t.Errorf("the copy's strings span %d bytes for %d bytes of text: they are not one allocation", hi-lo, total)
	}
}

// copy1575Strings returns every string a RequestCopy holds, through its
// methods, with the keys of its stored values and the stored strings.
func copy1575Strings(r *RequestCopy) []string {
	out := []string{r.Method(), r.Path(), r.FullPath(), r.RawQuery(), r.RequestID(), r.ClientIP(), r.Scheme(), r.Host()}
	for _, h := range r.Headers() {
		out = append(out, h[0], h[1])
	}
	for _, p := range r.Params() {
		out = append(out, p.Key, p.Value)
	}
	for k, v := range r.Keys() {
		out = append(out, k)
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Copy reads the Context and changes nothing on it: no cache is filled, the
// Context is not marked extended, and its state is the same afterwards.
func TestCopyLeavesTheContextAlone1575(t *testing.T) {
	s := newGapStream(&mockResponseWriter{})
	s.Headers = [][2]string{{"cookie", "a=1"}, {"x-a", "b"}}
	s.Path = "/p?x=1"
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	before := c.extended
	r := c.Copy()
	if c.extended != before || c.queryCached || c.cookieCached || len(c.keys) != 0 {
		t.Fatalf("Copy changed the Context: extended %v->%v, queryCached %v, cookieCached %v, keys %d",
			before, c.extended, c.queryCached, c.cookieCached, len(c.keys))
	}
	if v, _ := r.Cookie("a"); v != "1" || r.Query("x") != "1" {
		t.Fatalf("Cookie(a) = %q, Query(x) = %q", v, r.Query("x"))
	}
	if r.Keys() != nil {
		t.Fatalf("Keys() of a request with none stored = %v, want nil", r.Keys())
	}
}

// What a copy hands out is the caller's own: a change to it reaches neither
// the copy nor another caller.
func TestCopyHandsOutItsOwnSlicesAndMaps1575(t *testing.T) {
	c, _, s, _ := copy1575Context(t)
	defer s.Release()
	defer releaseContext(c)
	r := c.Copy()
	h := r.Headers()
	h[0][1] = "changed"
	p := r.Params()
	p[0].Value = "changed"
	k := r.Keys()
	k["token"] = "changed"
	q := r.QueryValues("q")
	q[0] = "changed"
	if r.Header("x-trace") != "abc123" || r.Param("id") != "42" || r.QueryValues("q")[0] != "one" {
		t.Fatal("a change to a returned slice reached the copy")
	}
	if v, _ := r.Get("token"); v != "tok-from-header" {
		t.Fatalf("a change to Keys() reached the copy: Get(token) = %v", v)
	}
}

// Several goroutines read one copy at once (QueryValues parses on its first
// call): under -race this reports nothing.
func TestCopyReadByManyGoroutines1575(t *testing.T) {
	c, _, s, _ := copy1575Context(t)
	defer s.Release()
	r := c.Copy()
	releaseContext(c)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got := r.QueryValues("q"); len(got) != 2 {
				t.Errorf("QueryValues(q) = %q", got)
			}
			if r.Header("x-trace") != "abc123" || len(r.Keys()) != 5 || len(r.Headers()) == 0 {
				t.Error("a concurrent read of the copy is wrong")
			}
			_, _ = r.Cookie("sid")
		})
	}
	wg.Wait()
}

// An HTTP/2 request: the pseudo-headers are among the copied headers, as
// Context.Header sees them, and Host and Scheme come from them.
func TestCopyOfAnHTTP2Request1575(t *testing.T) {
	s, _ := newTestStream("POST", "/h2?a=b")
	s.Headers[2][1] = "https"
	s.Headers = append(s.Headers, [2]string{"x-h2", "yes"})
	c := acquireContext(s)
	r := c.Copy()
	releaseContext(c)
	if r.Method() != "POST" || r.Path() != "/h2" || r.Query("a") != "b" || r.Header("x-h2") != "yes" ||
		r.Host() != "localhost" || r.Scheme() != "https" || r.Header(":authority") != "localhost" {
		t.Fatalf("copy of an HTTP/2 request: %s %s ?%s x-h2=%q host=%q scheme=%q",
			r.Method(), r.Path(), r.RawQuery(), r.Header("x-h2"), r.Host(), r.Scheme())
	}
	if r.Context() == nil {
		t.Fatal("Context() is nil")
	}
	if !strings.HasPrefix(r.Headers()[0][0], ":") {
		t.Fatalf("the first copied header is %q, want the :method pseudo-header", r.Headers()[0][0])
	}
}

// ---- from context_copy_snapshot_1575_test.go ----

type snapRecycled1575 struct{ n int }
type snapLeftOut1575 struct{ n int }

// A value whose type a middleware registered is held as its snapshot, or
// left out when it registered none; any other value is shared.
func TestCopyHoldsSnapshotsOfRegisteredValues1575(t *testing.T) {
	ctxkit.RegisterCopySnapshot(reflect.TypeFor[*snapRecycled1575](), func(v any) any {
		return &snapRecycled1575{n: v.(*snapRecycled1575).n}
	})
	ctxkit.RegisterCopySnapshot(reflect.TypeFor[*snapLeftOut1575](), nil)
	s := newGapStream(&mockResponseWriter{})
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	pooled := &snapRecycled1575{n: 7}
	kept := &struct{ n int }{1}
	c.Set("pooled", pooled)
	c.Set("out", &snapLeftOut1575{1})
	c.Set("kept", kept)
	r := c.Copy()
	v, ok := r.Get("pooled")
	if p, _ := v.(*snapRecycled1575); !ok || p == pooled || p.n != 7 {
		t.Fatalf("Get(pooled) = %v, %v: want a snapshot, not the stored pointer", v, ok)
	}
	if _, ok := r.Get("out"); ok {
		t.Fatal("a registered value with no snapshot is in the copy")
	}
	if v, _ := r.Get("kept"); v != kept {
		t.Fatalf("Get(kept) = %v, want the stored pointer", v)
	}
	if len(r.Keys()) != 2 {
		t.Fatalf("Keys() = %v", r.Keys())
	}
}

// ---- from context_double_release_test.go ----

// TestReleaseContextIsIdempotent is the celeris#512 regression guard.
//
// Returning one Context to contextPool twice lets two concurrent Get calls
// hand the SAME object to two goroutines, which then both write c.stream and
// c.index in acquireContext. The resulting data race does not surface at the
// double-release site — it surfaces in whatever unrelated code next draws
// from the pool, which is why the original report pointed at a session
// write-behind test that was entirely innocent.
//
// Two independent test helpers had this bug (a NewContextT that registers a
// cleanup release, paired with an explicit release), so the guard belongs in
// the release path itself rather than only in the callers.
func TestReleaseContextIsIdempotent(t *testing.T) {
	s := stream.NewStream(1)
	s.Headers = append(s.Headers,
		[2]string{":method", "GET"},
		[2]string{":path", "/"},
		[2]string{":scheme", "http"},
		[2]string{":authority", "localhost"},
	)
	c := acquireContext(s)

	releaseContext(c)
	releaseContext(c) // must be a no-op, not a second pool.Put

	// The pool must not hand this pointer out twice while it is "held".
	const n = 64
	seen := make(map[*Context]int, n)
	held := make([]*Context, 0, n)
	for i := 0; i < n; i++ {
		st := stream.NewStream(uint32(i + 2))
		st.Headers = append(st.Headers,
			[2]string{":method", "GET"},
			[2]string{":path", "/"},
			[2]string{":scheme", "http"},
			[2]string{":authority", "localhost"},
		)
		got := acquireContext(st)
		seen[got]++
		held = append(held, got)
	}
	for ptr, count := range seen {
		if count > 1 {
			t.Fatalf("contextPool handed out %p %d times while it was still held: "+
				"the pool contains a duplicate pointer, so two goroutines can own "+
				"one Context (celeris#512)", ptr, count)
		}
	}
	for _, h := range held {
		releaseContext(h)
	}
}

// ---- from context_gap_1598_test.go ----

// celeris#1598 (i) and (ii): a goroutine keeps the Context past its handler
// (no Detach) and calls a response method in the gap, after the release and
// before the next request on the connection is handed the same Context (HTTP/1
// caches one Context per connection). The call must return, not panic on the
// stream the release cleared, and the next request must not inherit anything:
// it is answered with its own response, with only its own headers.

// gapMethod is one exported response method called in the gap. call returns
// what the method returned (nil for a method with no error result).
type gapMethod struct {
	name string
	call func(c *Context) error
	// wantErr: the method has an error result and must return an error in the
	// gap (it would otherwise have written a response).
	wantErr bool
}

func gapMethods(t *testing.T) []gapMethod {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("late file"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys := fstest.MapFS{"f.txt": {Data: []byte("late file")}}
	tag := "@@LATE@@"
	return []gapMethod{
		{"Blob", func(c *Context) error { return c.Blob(200, "text/plain", []byte(tag)) }, true},
		{"String", func(c *Context) error { return c.String(200, "%s", tag) }, true},
		{"JSON", func(c *Context) error { return c.JSON(200, map[string]string{"k": tag}) }, true},
		{"XML", func(c *Context) error { return c.XML(200, gapXML{tag}) }, true},
		{"HTML", func(c *Context) error { return c.HTML(200, tag) }, true},
		{"NoContent", func(c *Context) error { return c.NoContent(204) }, true},
		{"Redirect", func(c *Context) error { return c.Redirect(302, "/"+tag) }, true},
		{"Status+StatusString", func(c *Context) error { return c.Status(418).StatusString(tag) }, true},
		{"StatusJSON", func(c *Context) error { return c.StatusJSON(map[string]string{"k": tag}) }, true},
		{"StatusXML", func(c *Context) error { return c.StatusXML(gapXML{tag}) }, true},
		{"StatusBlob", func(c *Context) error { return c.StatusBlob("text/plain", []byte(tag)) }, true},
		{"StreamReader", func(c *Context) error { return c.StreamReader(200, "text/plain", strings.NewReader(tag)) }, true},
		{"Respond", func(c *Context) error { return c.Respond(200, map[string]string{"k": tag}) }, true},
		{"AbortWithStatus", func(c *Context) error { return c.AbortWithStatus(403) }, true},
		{"FlushResponse", func(c *Context) error { return c.FlushResponse() }, true},
		{"Hijack", func(c *Context) error { _, err := c.Hijack(); return err }, true},
		{"File", func(c *Context) error { return c.File(filepath.Join(dir, "f.txt")) }, true},
		{"FileFromDir", func(c *Context) error { return c.FileFromDir(dir, "f.txt") }, true},
		{"FileFromFS", func(c *Context) error { return c.FileFromFS("f.txt", fsys) }, true},
		{"StreamWriter+Write", func(c *Context) error {
			sw := c.StreamWriter()
			if sw == nil {
				return errors.New("nil StreamWriter")
			}
			if err := sw.WriteHeader(200, [][2]string{{"x-late", tag}}); err == nil {
				return errors.New("WriteHeader returned nil")
			}
			_, err := sw.Write([]byte(tag))
			return err
		}, true},
		{"Status", func(c *Context) error { c.Status(418); return nil }, false},
		{"SetHeader", func(c *Context) error { c.SetHeader("x-late", tag); return nil }, false},
		{"SetHeaderTrust", func(c *Context) error { c.SetHeaderTrust("x-late", tag); return nil }, false},
		{"AppendRespHeader", func(c *Context) error { c.AppendRespHeader("x-late", tag); return nil }, false},
		{"AddHeader", func(c *Context) error { c.AddHeader("x-late", tag); return nil }, false},
		{"SetResponseHeaders", func(c *Context) error { c.SetResponseHeaders([][2]string{{"x-late", tag}}); return nil }, false},
		{"SetCookie", func(c *Context) error { c.SetCookie(&Cookie{Name: "late", Value: tag}); return nil }, false},
		{"DeleteCookie", func(c *Context) error { c.DeleteCookie("late", "/"); return nil }, false},
		{"Attachment", func(c *Context) error { c.Attachment(tag); return nil }, false},
		{"Inline", func(c *Context) error { c.Inline(tag); return nil }, false},
		{"Abort", func(c *Context) error { c.Abort(); return nil }, false},
		{"BufferResponse", func(c *Context) error { c.BufferResponse(); return nil }, false},
		{"CaptureResponse", func(c *Context) error { c.CaptureResponse(); return nil }, false},
		{"DiscardBufferedResponse", func(c *Context) error { c.DiscardBufferedResponse(); return nil }, false},
		{"SetResponseBody", func(c *Context) error { c.SetResponseBody([]byte(tag)); return nil }, false},
		{"OnRelease", func(c *Context) error { c.OnRelease(func() {}); return nil }, false},
	}
}

// gapXML is a body XML can encode.
type gapXML struct{ K string }

func newGapStream(rw stream.ResponseWriter) *stream.Stream {
	s := stream.NewH1Stream(1)
	s.Method, s.Path = "GET", "/r"
	s.ResponseWriter = rw
	return s
}

func TestReleasedContextRefusesAResponseInTheGap1598(t *testing.T) {
	for _, m := range gapMethods(t) {
		t.Run(m.name, func(t *testing.T) {
			rw := &mockResponseWriter{}
			s := newGapStream(rw)
			defer s.Release()
			c := acquireContext(s)
			if err := c.Blob(200, "text/plain", []byte("r1-body")); err != nil {
				t.Fatal(err)
			}
			releaseContext(c)

			// The gap: the kept Context, released, not yet handed over.
			rw.status, rw.headers, rw.body = 0, nil, nil
			var err error
			var panicked any
			func() {
				defer func() { panicked = recover() }()
				err = m.call(c)
			}()
			t.Logf("GAP %s: err=%v panic=%v", m.name, err, panicked)
			if panicked != nil {
				t.Fatalf("%s in the gap panicked: %v", m.name, panicked)
			}
			if m.wantErr && err == nil {
				t.Fatalf("%s in the gap returned nil, want an error", m.name)
			}
			if rw.status != 0 || rw.body != nil {
				t.Fatalf("%s in the gap wrote a response: %d %q", m.name, rw.status, rw.body)
			}

			// The next request on the connection gets the same Context, and
			// nothing of the gap call.
			c2 := acquireContext(s)
			if c2 != c {
				t.Fatal("the H1 stream did not hand back its cached Context")
			}
			if c2.written || c2.aborted || c2.bytesWritten != 0 || len(c2.respHeaders) != 0 ||
				c2.statusCode != 200 || c2.index != -1 || c2.extended || c2.bufferDepth != 0 ||
				c2.captureBody || c2.buffered || c2.streamWriter != nil || len(c2.onRelease) != 0 {
				t.Fatalf("the next request inherited state: written=%v aborted=%v bytes=%d headers=%q status=%d index=%d extended=%v bufferDepth=%d capture=%v buffered=%v onRelease=%d",
					c2.written, c2.aborted, c2.bytesWritten, c2.respHeaders, c2.statusCode, c2.index, c2.extended,
					c2.bufferDepth, c2.captureBody, c2.buffered, len(c2.onRelease))
			}
			if err := c2.Blob(200, "text/plain", []byte("r2-body")); err != nil {
				t.Fatalf("the next request's own Blob: %v", err)
			}
			want := [][2]string{{"content-type", "text/plain"}, {"content-length", "7"}}
			if rw.status != 200 || !bytes.Equal(rw.body, []byte("r2-body")) || fmt.Sprint(rw.headers) != fmt.Sprint(want) {
				t.Fatalf("the next request's response: %d %q %q, want 200 %q %q", rw.status, rw.headers, rw.body, want, "r2-body")
			}
			releaseContext(c2)
		})
	}
}

// Nothing between the release and the next acquire reads written as "a
// response was sent": the onRelease hooks run inside reset, before the
// release marks the Context, and see the request's own value.
func TestReleaseHooksSeeTheRequestsOwnWritten1598(t *testing.T) {
	for _, answer := range []bool{false, true} {
		rw := &mockResponseWriter{}
		s := newGapStream(rw)
		c := acquireContext(s)
		var seen []bool
		c.OnRelease(func() { seen = append(seen, c.IsWritten()) })
		if answer {
			_ = c.Blob(200, "text/plain", []byte("x"))
		}
		releaseContext(c)
		if len(seen) != 1 || seen[0] != answer {
			t.Fatalf("answered=%v: the onRelease hook saw IsWritten %v", answer, seen)
		}
		if !c.written {
			t.Fatal("a released Context does not read as written")
		}
		// The second release, on the connection's close, keeps it so.
		releaseContext(c)
		if !c.written {
			t.Fatal("a Context released twice does not read as written")
		}
		s.Release()
	}
}

// gapArg is a plausible argument of type t for a method called in the gap: the
// sweep below is about the released Context, not about bad arguments.
func gapArg(t reflect.Type) reflect.Value {
	switch t {
	case reflect.TypeFor[context.Context]():
		return reflect.ValueOf(context.WithValue(context.Background(), gapCtxKey{}, "late"))
	case reflect.TypeFor[io.Reader]():
		return reflect.ValueOf(strings.NewReader("@@LATE@@"))
	case reflect.TypeFor[fs.FS]():
		return reflect.ValueOf(fstest.MapFS{"f.txt": {Data: []byte("late file")}})
	case reflect.TypeFor[*Cookie]():
		return reflect.ValueOf(&Cookie{Name: "late", Value: "@@LATE@@"})
	}
	switch t.Kind() {
	case reflect.String:
		return reflect.ValueOf("x-late").Convert(t)
	case reflect.Int, reflect.Int64, reflect.Int32, reflect.Int16:
		return reflect.ValueOf(int64(302)).Convert(t)
	case reflect.Bool:
		return reflect.ValueOf(true)
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return reflect.ValueOf([]byte("@@LATE@@"))
		}
		v := reflect.MakeSlice(t, 1, 1)
		v.Index(0).Set(gapArg(t.Elem()))
		return v
	case reflect.Array:
		v := reflect.New(t).Elem()
		for i := range t.Len() {
			v.Index(i).Set(gapArg(t.Elem()))
		}
		return v
	case reflect.Func:
		return reflect.MakeFunc(t, func([]reflect.Value) []reflect.Value {
			out := make([]reflect.Value, t.NumOut())
			for i := range out {
				out[i] = reflect.Zero(t.Out(i))
			}
			return out
		})
	case reflect.Interface:
		return reflect.ValueOf(&struct{ K string }{"@@LATE@@"})
	case reflect.Pointer:
		return reflect.New(t.Elem())
	}
	return reflect.Zero(t)
}

type gapCtxKey struct{}

// gapStreams are the two shapes a kept Context is reused in: an HTTP/1
// connection's cached Context, and an HTTP/2 connection's (the processor's
// InlineCachedCtx, here set on the stream by hand).
func gapStreams() map[string]func() *stream.Stream {
	return map[string]func() *stream.Stream{
		"h1": func() *stream.Stream { return newGapStream(&mockResponseWriter{}) },
		"h2": func() *stream.Stream {
			s, _ := newTestStream("GET", "/r")
			return s
		},
	}
}

// celeris#1598, round 2: EVERY exported method of a released Context, called
// in the gap, returns without a panic; nothing it does reaches the read-only
// stand-in stream (byte-identical afterwards), and the next request on the
// connection inherits nothing.
func TestEveryContextMethodInTheGap1598(t *testing.T) {
	standIn := func() string { return fmt.Sprintf("%+v", stream.Released()) }
	before := standIn()
	ct := reflect.TypeFor[*Context]()
	for shape, mk := range gapStreams() {
		for i := range ct.NumMethod() {
			m := ct.Method(i)
			t.Run(shape+"/"+m.Name, func(t *testing.T) {
				s := mk()
				defer s.Release()
				c := acquireContext(s)
				if !s.IsH1() {
					s.CachedCtx = c // as the HTTP/2 processor's InlineCachedCtx
				}
				if err := c.Blob(200, "text/plain", []byte("r1-body")); err != nil {
					t.Fatal(err)
				}
				releaseContext(c)
				if c.stream != stream.Released() {
					t.Fatal("a released Context does not point at the stand-in")
				}

				args := []reflect.Value{reflect.ValueOf(c)}
				for j := 1; j < m.Type.NumIn(); j++ {
					in := m.Type.In(j)
					if m.Type.IsVariadic() && j == m.Type.NumIn()-1 {
						in = in.Elem()
					}
					args = append(args, gapArg(in))
				}
				func() {
					defer func() {
						if p := recover(); p != nil {
							t.Fatalf("%s in the gap panicked: %v", m.Name, p)
						}
					}()
					m.Func.Call(args)
				}()
				if after := standIn(); after != before {
					t.Fatalf("%s in the gap changed the stand-in stream:\nbefore %s\nafter  %s", m.Name, before, after)
				}

				c2 := acquireContext(s)
				if c2 != c {
					t.Fatal("the stream did not hand back its cached Context")
				}
				gapInherited(t, m.Name, c2, s)
				releaseContext(c2)
			})
		}
	}
}

// gapInherited fails if the freshly acquired Context carries anything a gap
// call left.
func gapInherited(t *testing.T, name string, c *Context, s *stream.Stream) {
	t.Helper()
	var bad []string
	chk := func(ok bool, what string) {
		if !ok {
			bad = append(bad, what)
		}
	}
	chk(!c.written && !c.aborted && !c.hijacked && !c.detached, "written/aborted/hijacked/detached")
	chk(c.bytesWritten == 0 && len(c.respHeaders) == 0, "bytesWritten/respHeaders")
	chk(c.statusCode == 200 && c.index == -1 && !c.extended, "statusCode/index/extended")
	chk(c.bufferDepth == 0 && !c.captureBody && !c.buffered && len(c.capturedBody) == 0, "buffering/capture")
	chk(c.streamWriter == nil && !c.streamTakenOnly && !c.streamUsed.Load(), "streamWriter")
	chk(len(c.onRelease) == 0 && c.beforeSend.Load() == nil, "onRelease/beforeSend")
	chk(c.requestID == "" && c.rawQuery == "" && c.method == "GET" && c.path == "/r", "requestID/rawQuery/method/path")
	chk(len(c.keys) == 0 && len(c.stringKeys) == 0, "keys")
	chk(c.clientIPOverride == "" && c.schemeOverride == "" && c.hostOverride == "", "overrides")
	chk(!c.queryCached && !c.cookieCached && !c.formParsed && c.formValues == nil, "request caches")
	chk(c.Context().Value(gapCtxKey{}) == nil, "ctx")
	chk(c.stream == s, "stream")
	if len(bad) > 0 {
		t.Fatalf("after %s in the gap the next request inherited: %v", name, bad)
	}
	// What a logger that captures bodies reads: a NoContent writes no body,
	// so the captured body is whatever the buffer still holds.
	c.CaptureResponse()
	if err := c.NoContent(204); err != nil {
		t.Fatalf("after %s in the gap the next request's NoContent: %v", name, err)
	}
	if b := c.ResponseBody(); len(b) != 0 {
		t.Fatalf("after %s in the gap the next request captured %q, want nothing", name, b)
	}
}

// SetResponseBody's bytes never reach the next request's captured body, from
// the gap or from a live request that calls it without buffering (that one
// predates celeris#1598; the same fix closes it).
func TestSetResponseBodyDoesNotReachTheNextRequest1598(t *testing.T) {
	for _, gap := range []bool{true, false} {
		s := newGapStream(&mockResponseWriter{})
		c := acquireContext(s)
		if !gap {
			c.SetResponseBody([]byte("@@REQUEST-1-BODY@@"))
		}
		_ = c.Blob(200, "text/plain", []byte("r1"))
		releaseContext(c)
		if gap {
			c.SetResponseBody([]byte("@@PREVIOUS-REQUEST@@"))
		}
		c2 := acquireContext(s)
		if c2 != c {
			t.Fatal("the stream did not hand back its cached Context")
		}
		c2.CaptureResponse()
		if err := c2.NoContent(204); err != nil {
			t.Fatal(err)
		}
		if b := c2.ResponseBody(); len(b) != 0 {
			t.Fatalf("gap=%v: the next request captured %q, want nothing", gap, b)
		}
		releaseContext(c2)
		s.Release()
	}
}

// ---- from context_layout_pin_1770_test.go ----

// celeris#1770: Context.upgraded sits in the padding after streamTakenOnly, so the
// Context's size and the offsets of its hot fields are those of main (64-bit).
func TestContextLayoutUnchanged1770(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("64-bit layout")
	}
	var c Context
	if got := unsafe.Sizeof(c); got != 1672 {
		t.Errorf("Sizeof(Context) = %d, want 1672", got)
	}
	if got := unsafe.Sizeof(StreamWriter{}); got != 80 {
		t.Errorf("Sizeof(StreamWriter) = %d, want 80", got)
	}
	for name, p := range map[string][2]uintptr{
		"streamWriter":    {unsafe.Offsetof(c.streamWriter), 616},
		"streamTakenOnly": {unsafe.Offsetof(c.streamTakenOnly), 624},
		"upgraded":        {unsafe.Offsetof(c.upgraded), 625},
		"streamUsed":      {unsafe.Offsetof(c.streamUsed), 628},
		"detached":        {unsafe.Offsetof(c.detached), 632},
	} {
		if p[0] != p[1] {
			t.Errorf("offset of %s = %d, want %d", name, p[0], p[1])
		}
	}
}

// ---- from context_test.go ----

type mockResponseWriter struct {
	status  int
	headers [][2]string
	body    []byte
}

func (m *mockResponseWriter) WriteResponse(_ *stream.Stream, status int, headers [][2]string, body []byte) error {
	m.status = status
	m.headers = make([][2]string, len(headers))
	copy(m.headers, headers)
	m.body = make([]byte, len(body))
	copy(m.body, body)
	return nil
}

func newTestStream(method, path string) (*stream.Stream, *mockResponseWriter) {
	s := stream.NewStream(1)
	s.Headers = [][2]string{
		{":method", method},
		{":path", path},
		{":scheme", "http"},
		{":authority", "localhost"},
	}
	rw := &mockResponseWriter{}
	s.ResponseWriter = rw
	return s, rw
}

type mockHijackerResponseWriter struct {
	mockResponseWriter
	hijackFn func(*stream.Stream) (net.Conn, error)
}

func (m *mockHijackerResponseWriter) Hijack(s *stream.Stream) (net.Conn, error) {
	return m.hijackFn(s)
}

var _ stream.Hijacker = (*mockHijackerResponseWriter)(nil)

func TestContextAcquireRelease(t *testing.T) {
	s, _ := newTestStream("GET", "/test?foo=bar")
	defer s.Release()

	c := acquireContext(s)
	if c.Method() != "GET" {
		t.Fatalf("expected GET, got %s", c.Method())
	}
	if c.Path() != "/test" {
		t.Fatalf("expected /test, got %s", c.Path())
	}
	if c.Query("foo") != "bar" {
		t.Fatalf("expected bar, got %s", c.Query("foo"))
	}
	releaseContext(c)

	if c.method != "" {
		t.Fatal("expected reset after release")
	}
}

func TestContextAbort(t *testing.T) {
	s, _ := newTestStream("GET", "/abort")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	secondCalled := false
	c.handlers = []HandlerFunc{
		func(c *Context) error {
			c.Abort()
			return nil
		},
		func(_ *Context) error {
			secondCalled = true
			return nil
		},
	}
	_ = c.Next()

	if secondCalled {
		t.Fatal("second handler should not have been called after abort")
	}
	if !c.IsAborted() {
		t.Fatal("expected aborted")
	}
}

func TestContextNext(t *testing.T) {
	s, _ := newTestStream("GET", "/next")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	order := ""
	c.handlers = []HandlerFunc{
		func(c *Context) error {
			order += "1"
			_ = c.Next()
			order += "3"
			return nil
		},
		func(_ *Context) error {
			order += "2"
			return nil
		},
	}
	_ = c.Next()

	if order != "123" {
		t.Fatalf("expected order 123, got %s", order)
	}
}

func TestContextSetGet(t *testing.T) {
	s, _ := newTestStream("GET", "/kv")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	_, ok := c.Get("key")
	if ok {
		t.Fatal("expected not found")
	}

	c.Set("key", "value")
	v, ok := c.Get("key")
	if !ok || v != "value" {
		t.Fatalf("expected value, got %v", v)
	}
}

func TestContextContext(t *testing.T) {
	s, _ := newTestStream("GET", "/ctx")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// Default context should be non-nil.
	ctx := c.Context()
	if ctx == nil {
		t.Fatal("expected non-nil context")
	}

	// SetContext should override.
	type ctxKey struct{}
	custom := context.WithValue(context.Background(), ctxKey{}, "test-value")
	c.SetContext(custom)

	got := c.Context()
	if got != custom {
		t.Fatal("expected custom context")
	}
	if got.Value(ctxKey{}) != "test-value" {
		t.Fatal("expected context value")
	}
}

func TestContextContextResetOnRelease(t *testing.T) {
	s, _ := newTestStream("GET", "/ctx-reset")
	defer s.Release()

	c := acquireContext(s)
	type ctxKey struct{}
	c.SetContext(context.WithValue(context.Background(), ctxKey{}, "val"))
	releaseContext(c)

	if c.ctx != nil {
		t.Fatal("expected ctx to be nil after release")
	}
}

func TestContextFullPath(t *testing.T) {
	s, _ := newTestStream("GET", "/users/42")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// Not set yet.
	if c.FullPath() != "" {
		t.Fatalf("expected empty fullPath, got %q", c.FullPath())
	}

	c.fullPath = "/users/:id"
	if c.FullPath() != "/users/:id" {
		t.Fatalf("expected /users/:id, got %q", c.FullPath())
	}
}

// TestContextResetWithOverflowedRespHeaders locks in the overflow-safe
// reset path. Pre-fix (probatorium nightly 25993346060 root cause) a
// middleware stack that emitted ≥ 17 response headers (kitchen_sink:
// recovery + requestid + secure × 8 + cors + ratelimit × 3 + etag +
// cache + x-cache + x-request-id) caused c.reset() to slice the
// fixed-size respHdrBuf beyond its capacity:
//
//	clear(c.respHdrBuf[:n])  →  panic: runtime error: slice bounds
//	                            out of range [:n] with length len(respHdrBuf)
//
// On the iouring/epoll engines the panic propagated through
// recoverAndRelease AFTER WriteResponse had queued bytes into the
// per-conn writeBuf but BEFORE the worker's flushSend pushed those
// bytes to the socket — the client saw zero bytes, the connection
// stalled, the validator's walker timed out. std-engine escaped
// the wire-visible damage because net/http writes inline.
func TestContextResetWithOverflowedRespHeaders(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	// Push 28 headers — overflows respHdrBuf (24 slots) and forces
	// append() to allocate a new backing array.
	const nHdr = 28
	for i := 0; i < nHdr; i++ {
		c.SetHeader("x-test-"+strconv.Itoa(i), "v")
	}
	if got := len(c.respHeaders); got != nHdr {
		t.Fatalf("expected %d headers staged, got %d", nHdr, got)
	}

	// Pre-fix this would panic with "slice bounds out of range
	// [:28] with length 24". Recover so the test framework reports
	// the panic clearly rather than crashing the whole process.
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("reset panicked with overflowed respHeaders: %v", r)
		}
	}()
	releaseContext(c)

	// After release, respHeaders is reset back to respHdrBuf[:0].
	if cap(c.respHeaders) < len(c.respHdrBuf) {
		t.Fatalf("respHeaders capacity collapsed below respHdrBuf size: cap=%d", cap(c.respHeaders))
	}
}

// TestContextRespHeaderOverflowReuseZeroAlloc locks in celeris#360: once a
// middleware stack pushes respHeaders past the inline respHdrBuf, the grown
// heap backing array is retained as respHdrScratch and reused on every
// subsequent request — so an overflow route allocates the backing array ONCE
// per pooled Context, not once per request.
func TestContextRespHeaderOverflowReuseZeroAlloc(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	// 25 clean lowercase headers > respHdrBuf's 24 slots → forces the heap path.
	hdrs := [][2]string{
		{"h00", "v"}, {"h01", "v"}, {"h02", "v"}, {"h03", "v"}, {"h04", "v"},
		{"h05", "v"}, {"h06", "v"}, {"h07", "v"}, {"h08", "v"}, {"h09", "v"},
		{"h10", "v"}, {"h11", "v"}, {"h12", "v"}, {"h13", "v"}, {"h14", "v"},
		{"h15", "v"}, {"h16", "v"}, {"h17", "v"}, {"h18", "v"}, {"h19", "v"},
		{"h20", "v"}, {"h21", "v"}, {"h22", "v"}, {"h23", "v"}, {"h24", "v"},
	}
	avg := testing.AllocsPerRun(500, func() {
		for _, h := range hdrs {
			c.SetHeader(h[0], h[1])
		}
		c.reset()
	})
	if avg != 0 {
		t.Fatalf("overflowed respHeaders must reuse the scratch backing array: got %.2f allocs/op, want 0", avg)
	}
	if cap(c.respHdrScratch) < len(hdrs) {
		t.Fatalf("respHdrScratch should retain a >=%d cap backing array, got cap=%d", len(hdrs), cap(c.respHdrScratch))
	}
}

// nopRW is a no-op ResponseWriter so an alloc test can isolate the Context path
// from the mock writer's own header/body copies.
type nopRW struct{}

func (nopRW) WriteResponse(_ *stream.Stream, _ int, _ [][2]string, _ []byte) error { return nil }

// TestContextBlobManyHeadersZeroAlloc locks in the chain-fullstack fix: when a
// response carries more than the inline-buffer's headers (25 user + content-type
// + content-length = 27 > 24), Blob must reuse blobHdrScratch instead of
// allocating make([][2]string,0,total) every request — that was the dominant
// per-request allocation (≈77% of chain-fullstack allocs → GC pressure).
func TestContextBlobManyHeadersZeroAlloc(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()
	s.ResponseWriter = nopRW{} // the default mock writer allocates; isolate Blob
	c := acquireContext(s)
	defer releaseContext(c)

	// 25 user headers ⇒ total 27 > respHdrBuf's 24 ⇒ Blob's many-header path.
	const nUser = 25
	for i := 0; i < nUser; i++ {
		c.SetHeader("h"+strconv.Itoa(i), "v")
	}
	body := []byte("hello")
	avg := testing.AllocsPerRun(500, func() {
		c.written = false
		_ = c.Blob(200, "application/json", body)
	})
	if avg != 0 {
		t.Fatalf("Blob many-header path must reuse blobHdrScratch: got %.2f allocs/op, want 0", avg)
	}
	if cap(c.blobHdrScratch) < nUser+2 {
		t.Fatalf("blobHdrScratch should retain a >=%d cap backing array, got cap=%d", nUser+2, cap(c.blobHdrScratch))
	}
}

// TestContextFullStackHeadersInlineNoScratch locks in the B4 respHdrBuf bump:
// a fullstack-volume response (18 user headers + content-type + content-length
// = 20) now fits the inline respHdrBuf, so neither the respHdrScratch (SetHeader
// overflow) nor the blobHdrScratch (Blob overflow) heap backing array is ever
// allocated for it. With the old 16-slot buffer both were forced into being on
// the first such request per pooled Context; 24 slots absorb the chain inline.
func TestContextFullStackHeadersInlineNoScratch(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()
	s.ResponseWriter = nopRW{}
	c := acquireContext(s)
	defer releaseContext(c)
	// Start from a pristine inline buffer: a pooled Context may carry a warm
	// scratch array from a prior test, which would mask the buffer-size check.
	c.respHeaders = c.respHdrBuf[:0]
	c.respHdrScratch = nil
	c.blobHdrScratch = nil

	for i := 0; i < 18; i++ {
		c.SetHeaderTrust("h"+strconv.Itoa(i), "v")
	}
	if got, want := len(c.respHeaders), 18; got != want {
		t.Fatalf("expected %d staged headers, got %d", want, got)
	}
	// 18 user headers must not have grown respHeaders off the inline buffer.
	if cap(c.respHeaders) > len(c.respHdrBuf) {
		t.Fatalf("18 headers escaped the inline respHdrBuf: cap=%d > %d", cap(c.respHeaders), len(c.respHdrBuf))
	}
	if c.respHdrScratch != nil {
		t.Fatal("respHdrScratch allocated for a 18-header response that fits inline")
	}
	if err := c.Blob(200, "application/json", []byte("hello")); err != nil {
		t.Fatalf("Blob: %v", err)
	}
	// 20 total headers (18 + content-type + content-length) must not have hit
	// Blob's many-header scratch path.
	if c.blobHdrScratch != nil {
		t.Fatal("blobHdrScratch allocated for a 20-header response that fits inline")
	}
}

func TestContextFullPathResetOnRelease(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	c.fullPath = "/test"
	releaseContext(c)

	if c.fullPath != "" {
		t.Fatal("expected fullPath to be empty after release")
	}
}

func TestContextAddParam(t *testing.T) {
	s, _ := newTestStream("GET", "/users/42")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.params = append(c.params, Param{Key: "id", Value: "42"})
	if c.Param("id") != "42" {
		t.Fatalf("expected 42, got %s", c.Param("id"))
	}
}

func TestContextNoDeadlineFromWriteTimeout(t *testing.T) {
	// WriteTimeout is enforced at the engine level via timer wheel, not
	// via context.WithTimeout. The handler's context should NOT have a deadline.
	s := New(Config{WriteTimeout: 5 * time.Second})
	var hadDeadline bool
	s.GET("/test", func(c *Context) error {
		_, ok := c.Context().Deadline()
		hadDeadline = ok
		return c.String(200, "ok")
	})

	adapter := &routerAdapter{server: s}
	st, _ := newTestStream("GET", "/test")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if hadDeadline {
		t.Fatal("expected no context deadline — WriteTimeout is engine-level")
	}
	st.Release()
}

func TestContextNoDeadlineWithoutTimeout(t *testing.T) {
	s := New(Config{})
	var hadDeadline bool
	s.GET("/test", func(c *Context) error {
		_, ok := c.Context().Deadline()
		hadDeadline = ok
		return c.String(200, "ok")
	})

	adapter := &routerAdapter{server: s}
	st, _ := newTestStream("GET", "/test")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if hadDeadline {
		t.Fatal("expected no deadline without WriteTimeout")
	}
	st.Release()
}

func TestContextKeys(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if c.Keys() != nil {
		t.Fatal("expected nil for empty keys")
	}

	c.Set("user", "alice")
	c.Set("role", "admin")

	keys := c.Keys()
	if len(keys) != 2 {
		t.Fatalf("expected 2 keys, got %d", len(keys))
	}
	if keys["user"] != "alice" || keys["role"] != "admin" {
		t.Fatalf("unexpected keys: %v", keys)
	}

	// Verify it's a copy — mutating returned map doesn't affect context.
	keys["user"] = "modified"
	v, _ := c.Get("user")
	if v != "alice" {
		t.Fatal("Keys() should return a copy")
	}
}

func TestOnReleaseFiresOnRelease(t *testing.T) {
	s, _ := newTestStream("GET", "/release")
	defer s.Release()

	c := acquireContext(s)
	var fired bool
	c.OnRelease(func() { fired = true })
	releaseContext(c)

	if !fired {
		t.Fatal("expected OnRelease callback to fire during releaseContext")
	}
}

func TestOnReleaseLIFOOrder(t *testing.T) {
	s, _ := newTestStream("GET", "/lifo")
	defer s.Release()

	c := acquireContext(s)
	var order []int
	c.OnRelease(func() { order = append(order, 1) })
	c.OnRelease(func() { order = append(order, 2) })
	c.OnRelease(func() { order = append(order, 3) })
	releaseContext(c)

	if len(order) != 3 || order[0] != 3 || order[1] != 2 || order[2] != 1 {
		t.Fatalf("expected LIFO order [3 2 1], got %v", order)
	}
}

func TestOnReleasePanicRecovery(t *testing.T) {
	s, _ := newTestStream("GET", "/panic-release")
	defer s.Release()

	c := acquireContext(s)
	var normalFired bool
	c.OnRelease(func() { normalFired = true })
	c.OnRelease(func() { panic("boom") })
	releaseContext(c)

	if !normalFired {
		t.Fatal("expected normal callback to fire even after panic in another")
	}
}

func TestOnReleaseResetClearsCallbacks(t *testing.T) {
	s, _ := newTestStream("GET", "/clear")
	defer s.Release()

	c := acquireContext(s)
	callCount := 0
	c.OnRelease(func() { callCount++ })
	releaseContext(c)

	if callCount != 1 {
		t.Fatalf("expected 1 call, got %d", callCount)
	}

	// Re-acquire and release again without registering new callbacks.
	// The callback must NOT fire a second time.
	c2 := acquireContext(s)
	releaseContext(c2)

	if callCount != 1 {
		t.Fatalf("expected callback count to remain 1 after reuse, got %d", callCount)
	}
}

func TestHandleUnmatchedFallback(t *testing.T) {
	// Custom 404 handler that returns nil without writing should fall back
	// to default response.
	s, rw := newTestStream("GET", "/nonexistent")
	defer s.Release()

	srv := New(Config{Addr: ":0"})
	srv.NotFound(func(_ *Context) error {
		// deliberately don't write anything
		return nil
	})
	srv.GET("/other", func(c *Context) error { return c.String(200, "ok") })

	adapter := &routerAdapter{server: srv}
	_ = adapter.HandleStream(context.Background(), s)

	if rw.status != 404 {
		t.Fatalf("expected 404 fallback response, got %d", rw.status)
	}
}

func TestContextStartTime(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	before := time.Now()
	c := acquireContext(s)
	c.startTime = time.Now()
	after := time.Now()
	defer releaseContext(c)

	st := c.StartTime()
	if st.IsZero() {
		t.Fatal("expected non-zero StartTime")
	}
	if st.Before(before) || st.After(after) {
		t.Fatalf("StartTime %v not within bracket [%v, %v]", st, before, after)
	}
}

// ---- from del_resp_header_846_test.go ----

// TestDelRespHeaderClearsTheVacatedSlot846: delRespHeader shifts the later
// headers down and must not leave a copy of the last one past the new length.
// reset clears up to len only, so a stale slot would keep pointing into
// whatever the header's strings referenced (a request buffer, on the native
// engines) until the next request overwrote it.
func TestDelRespHeaderClearsTheVacatedSlot846(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	c.SetHeader("a", "1")
	c.SetHeader("b", "2")
	c.SetHeader("c", "3")
	c.delRespHeader("a")

	if got := c.respHeaders; len(got) != 2 || got[0] != [2]string{"b", "2"} || got[1] != [2]string{"c", "3"} {
		t.Fatalf("headers after delete: %v; want [b=2 c=3]", got)
	}
	if tail := c.respHeaders[:3][2]; tail != ([2]string{}) {
		t.Fatalf("slot past the end holds %v after the delete; want it cleared", tail)
	}
	c.delRespHeader("missing") // no header: nothing changes
	if len(c.respHeaders) != 2 {
		t.Fatalf("deleting a missing header changed the list: %v", c.respHeaders)
	}
}

// ---- from errors_test.go ----

func TestHTTPErrorType(t *testing.T) {
	he := NewHTTPError(404, "not found")
	if he.Code != 404 {
		t.Fatalf("expected 404, got %d", he.Code)
	}
	if he.Message != "not found" {
		t.Fatalf("expected 'not found', got %s", he.Message)
	}
	if he.Error() != "code=404, message=not found" {
		t.Fatalf("unexpected Error(): %s", he.Error())
	}

	// With wrapped error.
	inner := fmt.Errorf("db error")
	he.Err = inner
	if he.Unwrap() != inner {
		t.Fatal("expected Unwrap to return inner error")
	}
}

func TestHTTPErrorWithError(t *testing.T) {
	inner := fmt.Errorf("database connection failed")
	he := NewHTTPError(500, "internal error").WithError(inner)

	if he.Code != 500 {
		t.Fatalf("expected 500, got %d", he.Code)
	}
	if he.Message != "internal error" {
		t.Fatalf("expected 'internal error', got %s", he.Message)
	}
	if he.Err != inner {
		t.Fatal("expected wrapped error")
	}
	if he.Unwrap() != inner {
		t.Fatal("Unwrap should return inner error")
	}

	// Error() should include the wrapped error.
	errStr := he.Error()
	if !strings.Contains(errStr, "database connection failed") {
		t.Fatalf("expected error string to contain inner error, got %s", errStr)
	}
	if !strings.Contains(errStr, "code=500") {
		t.Fatalf("expected error string to contain code, got %s", errStr)
	}
}

func TestAbortWithStatusReturnsError(t *testing.T) {
	s, rw := newTestStream("GET", "/abort-status")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	err := c.AbortWithStatus(403)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if rw.status != 403 {
		t.Fatalf("expected 403, got %d", rw.status)
	}
	if !c.IsAborted() {
		t.Fatal("expected aborted")
	}
}

func TestNextErrorPropagation(t *testing.T) {
	s, _ := newTestStream("GET", "/err")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	handlerErr := fmt.Errorf("handler failed")
	c.handlers = []HandlerFunc{
		func(_ *Context) error {
			return handlerErr
		},
	}

	err := c.Next()
	if err != handlerErr {
		t.Fatalf("expected handlerErr, got %v", err)
	}
}

func TestNextErrorShortCircuit(t *testing.T) {
	s, _ := newTestStream("GET", "/short")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	secondCalled := false
	c.handlers = []HandlerFunc{
		func(_ *Context) error {
			return fmt.Errorf("stop")
		},
		func(_ *Context) error {
			secondCalled = true
			return nil
		},
	}

	err := c.Next()
	if err == nil {
		t.Fatal("expected error")
	}
	if secondCalled {
		t.Fatal("second handler should not have been called after error")
	}
}

func TestMiddlewareErrorSwallow(t *testing.T) {
	s, _ := newTestStream("GET", "/swallow")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{
		func(c *Context) error {
			err := c.Next()
			if err != nil {
				// Middleware swallows the error.
				return nil
			}
			return nil
		},
		func(_ *Context) error {
			return fmt.Errorf("downstream error")
		},
	}

	err := c.Next()
	if err != nil {
		t.Fatalf("expected nil after swallow, got %v", err)
	}
}

// ---- from pre_mark_panic_test.go ----

// A panic in the Server.Pre chain leaves no Context marked as being in it: the
// mark is cleared where the panic is recovered, and the connection's next
// request runs on the same Context.
func TestPanicInPreLeavesNoMark(t *testing.T) {
	var first, second *Context
	srv := New(Config{})
	srv.Pre(func(c *Context) error {
		if !c.preRouting {
			t.Error("the Pre chain runs unmarked")
		}
		if c.Path() == "/panic" {
			first = c
			panic("in Pre")
		}
		return c.Next()
	})
	srv.GET("/ok", func(c *Context) error {
		second = c
		return c.String(200, "marked=%t", c.preRouting)
	})
	state := conn.NewH1State()
	var out []byte
	write := func(b []byte) { out = append(out, b...) }
	send := func(path string) {
		_ = conn.ProcessH1(context.Background(), []byte("GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
	}
	send("/panic")
	if first == nil || first.preRouting {
		t.Fatalf("after a panic in Pre the Context is missing or still marked (seen: %v)", first != nil)
	}
	out = out[:0]
	send("/ok")
	if second != first {
		t.Fatalf("the next request ran on another Context (%p, %p): the check above says nothing about reuse", first, second)
	}
	if !strings.HasSuffix(string(out), "marked=false") {
		t.Fatalf("the handler after a panic in Pre answered %q", out)
	}
}

// ---- from reuse_contexts_seam_1575_test.go ----

// celeris#1575: in a race or validation build a Context is never reused
// (retireContext). This package's tests run under -race in CI, and many of
// them test the pooled path itself (a Context cached on the connection and
// handed to its next request, the release and the next acquire, the gap after
// the release), so they keep it through the test-only seam. A program outside
// the module cannot reach the seam; celeristest's tests run without it and
// prove the default (kept_context_race_1575_test.go there).
func init() { testhooks.ReuseContexts.Store(true) }

// The seam keeps the production path in every build of this package: two
// requests on one HTTP/1 stream get the same Context, released between them.
func TestTheSuiteKeepsThePooledPath1575(t *testing.T) {
	if !testhooks.ReuseContexts.Load() {
		t.Fatal("the seam is not set in the root package's tests")
	}
	s := stream.NewH1Stream(1)
	s.Method, s.Path = "GET", "/a"
	s.ResponseWriter = &mockResponseWriter{}
	defer s.Release()
	c1 := acquireContext(s)
	releaseContext(c1)
	s.Method, s.Path = "GET", "/b"
	c2 := acquireContext(s)
	defer releaseContext(c2)
	if c1 != c2 {
		t.Fatalf("the second request on the stream got a new Context (keptContextCheck=%v): the seam did not keep the pooled path", keptContextCheck)
	}
	if c2.Path() != "/b" {
		t.Fatalf("Path = %q, want /b", c2.Path())
	}
}

// ---- from scheme_924_test.go ----

// TestContextSchemeIsHTTPOrHTTPS924: celeris#924's family. Scheme returned
// the request's :scheme pseudo-header as the client sent it. On epoll and
// io_uring an h2c client chooses that value freely (the protocol layer checks
// only that it is present and not repeated), so a middleware that keys on
// Scheme (otel's url.scheme metric attribute) or builds a URL from it
// (redirect, rewrite) took whatever the client made up. Scheme now returns
// "https" when the pseudo-header says https, in any case, and "http"
// otherwise, as its godoc always said. An override set with SetScheme is
// returned as set.
func TestContextSchemeIsHTTPOrHTTPS924(t *testing.T) {
	for _, tc := range []struct {
		pseudo string // "" removes the :scheme pseudo-header
		want   string
	}{
		{"http", "http"},
		{"https", "https"},
		{"HTTPS", "https"},
		{"Http", "http"},
		{"x-made-up-1", "http"},
		{"javascript", "http"},
		{"https\x00", "http"},
		{"", "http"},
	} {
		s, _ := newTestStream("GET", "/test")
		kept := s.Headers[:0]
		for _, h := range s.Headers {
			if h[0] == ":scheme" {
				if tc.pseudo == "" {
					continue
				}
				h[1] = tc.pseudo
			}
			kept = append(kept, h)
		}
		s.Headers = kept
		c := acquireContext(s)
		if got := c.Scheme(); got != tc.want {
			t.Errorf(":scheme %q: Scheme() = %q, want %q", tc.pseudo, got, tc.want)
		}
		if got, want := c.IsTLS(), tc.want == "https"; got != want {
			t.Errorf(":scheme %q: IsTLS() = %v, want %v", tc.pseudo, got, want)
		}
		releaseContext(c)
		s.Release()
	}

	// An override is the server's own choice, returned as set.
	s, _ := newTestStream("GET", "/test")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	c.SetScheme("https")
	if got := c.Scheme(); got != "https" {
		t.Errorf("SetScheme(https): Scheme() = %q", got)
	}
}

// ---- from types_test.go ----

func TestSameSiteString(t *testing.T) {
	tests := []struct {
		ss   SameSite
		want string
	}{
		{SameSiteDefaultMode, ""},
		{SameSiteLaxMode, "Lax"},
		{SameSiteStrictMode, "Strict"},
		{SameSiteNoneMode, "None"},
		{SameSite(99), ""},
	}
	for _, tt := range tests {
		if got := tt.ss.String(); got != tt.want {
			t.Errorf("SameSite(%d).String() = %q, want %q", tt.ss, got, tt.want)
		}
	}
}
