package celeris

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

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
