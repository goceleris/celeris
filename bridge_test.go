package celeris

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ---- from bridge_headers_test.go ----

// adaptHeaderLines runs a chain of one middleware that sets the headers in
// before and the adapted handler h, and returns the response's header lines
// by lowercase name.
func adaptHeaderLines(t *testing.T, before [][2]string, h http.HandlerFunc) map[string][]string {
	t.Helper()
	got, _ := adaptResponse(t, "GET", before, h)
	return got
}

// adaptResponse is adaptHeaderLines for a request of the given method; it also
// returns the response status.
func adaptResponse(t *testing.T, method string, before [][2]string, h http.HandlerFunc) (map[string][]string, int) {
	t.Helper()
	s, rw := newTestStream(method, "/h")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	c.handlers = []HandlerFunc{
		func(c *Context) error {
			for _, kv := range before {
				c.AddHeader(kv[0], kv[1])
			}
			return c.Next()
		},
		AdaptFunc(h),
	}
	if err := c.Next(); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, kv := range rw.headers {
		got[kv[0]] = append(got[kv[0]], kv[1])
	}
	return got, rw.status
}

func wantLines(t *testing.T, got map[string][]string, name string, want ...string) {
	t.Helper()
	if !slices.Equal(got[name], want) {
		t.Errorf("%s lines = %q, want %q (all: %q)", name, got[name], want, got)
	}
}

// A header the handler sets replaces the one a middleware set earlier; the
// header the handler did not touch stays.
func TestAdaptSetReplacesMiddlewareHeader(t *testing.T) {
	got := adaptHeaderLines(t,
		[][2]string{{"access-control-allow-origin", "*"}, {"x-frame-options", "DENY"}},
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "https://a.example")
			_, _ = w.Write([]byte("ok"))
		})
	wantLines(t, got, "access-control-allow-origin", "https://a.example")
	wantLines(t, got, "x-frame-options", "DENY")
}

// The handler's first value replaces and the others are added, the way
// net/http's Set followed by Add leaves the header.
func TestAdaptSetThenAddKeepsAllHandlerValues(t *testing.T) {
	got := adaptHeaderLines(t,
		[][2]string{{"x-multi", "mw"}},
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Multi", "h1")
			w.Header().Add("X-Multi", "h2")
		})
	wantLines(t, got, "x-multi", "h1", "h2")
}

// A header the handler did not set is not touched, and an adapted handler
// that sets nothing leaves every middleware header as it was.
func TestAdaptSetsNothing(t *testing.T) {
	before := [][2]string{
		{"access-control-allow-origin", "*"},
		{"set-cookie", "s=1"},
		{"vary", "Origin"},
		{"x-request-id", "abc"},
	}
	got := adaptHeaderLines(t, before, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	for _, kv := range before {
		wantLines(t, got, kv[0], kv[1])
	}
	// An empty list for a name is a no-op, not a delete.
	got = adaptHeaderLines(t, before, func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["X-Request-Id"] = nil
	})
	wantLines(t, got, "x-request-id", "abc")
}

// Set-Cookie is appended: a cookie from a middleware (a session) survives the
// handler's own cookies.
func TestAdaptSetCookieAppends(t *testing.T) {
	got := adaptHeaderLines(t,
		[][2]string{{"set-cookie", "sid=1; Path=/"}},
		func(w http.ResponseWriter, _ *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "pref", Value: "dark", Path: "/"})
			w.Header().Add("Set-Cookie", "a=b")
		})
	if len(got["set-cookie"]) != 3 || got["set-cookie"][0] != "sid=1; Path=/" {
		t.Fatalf("set-cookie lines = %q, want the session cookie and both handler cookies", got["set-cookie"])
	}
	for _, want := range []string{"pref=dark; Path=/", "a=b"} {
		if !slices.Contains(got["set-cookie"], want) {
			t.Errorf("set-cookie lines = %q, missing %q", got["set-cookie"], want)
		}
	}
}

// Every append-only name keeps the middleware's line and gains the handler's.
func TestAdaptAppendOnlyNames(t *testing.T) {
	names := []string{"Set-Cookie", "Vary", "Link", "Warning", "WWW-Authenticate",
		"Proxy-Authenticate", "Via", "Server-Timing"}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			lk := strings.ToLower(name)
			got := adaptHeaderLines(t, [][2]string{{lk, "mw"}}, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(name, "h1")
				w.Header().Add(name, "h2")
			})
			wantLines(t, got, lk, "mw", "h1", "h2")
		})
	}
}

// A handler that adds two Vary values after a middleware's Vary leaves three
// lines.
func TestAdaptVaryAfterMiddlewareVary(t *testing.T) {
	got := adaptHeaderLines(t,
		[][2]string{{"vary", "Origin"}},
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Add("Vary", "Accept-Encoding")
			w.Header().Add("Vary", "Accept-Language")
		})
	wantLines(t, got, "vary", "Origin", "Accept-Encoding", "Accept-Language")
}

// Cache-Control is a replaced name: a handler's Set overrides a middleware's
// default.
func TestAdaptCacheControlReplaces(t *testing.T) {
	got := adaptHeaderLines(t,
		[][2]string{{"cache-control", "no-store"}},
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "max-age=60")
		})
	wantLines(t, got, "cache-control", "max-age=60")
}

// Names are matched in any case. A middleware's lowercase name is replaced by
// the handler's canonical one, and a handler map holding the same name in two
// cases (written to the map directly) replaces once and keeps both values,
// not the last one a map iteration happens to reach.
func TestAdaptHeaderNameCase(t *testing.T) {
	got := adaptHeaderLines(t,
		[][2]string{{"x-case", "mw"}, {"x-other", "mw"}},
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["X-Case"] = []string{"canon"}
			w.Header()["x-case"] = []string{"lower"}
			w.Header()["X-OTHER"] = []string{"upper"}
		})
	if len(got["x-case"]) != 2 || !slices.Contains(got["x-case"], "canon") || !slices.Contains(got["x-case"], "lower") {
		t.Errorf("x-case lines = %q, want canon and lower and no mw", got["x-case"])
	}
	wantLines(t, got, "x-other", "upper")
}

// Content-Type still comes from the handler through Blob, once.
func TestAdaptContentTypeOnce(t *testing.T) {
	got := adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
	})
	wantLines(t, got, "content-type", "text/plain")
}

// With no middleware header in the way, the handler's headers all arrive, in
// the order the first value then the rest.
func TestAdaptNewHeadersAdded(t *testing.T) {
	got := adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("X-New", "1")
		w.Header().Add("X-New", "2")
		w.Header().Set("X-Single", "s")
	})
	wantLines(t, got, "x-new", "1", "2")
	wantLines(t, got, "x-single", "s")
}

// A value with CR LF is still stripped on the replace path.
func TestAdaptSetStripsNewlines(t *testing.T) {
	got := adaptHeaderLines(t, [][2]string{{"x-a", "mw"}}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["X-A"] = []string{"a\r\nx-b: 1"}
	})
	wantLines(t, got, "x-a", "ax-b: 1")
	if _, ok := got["x-b"]; ok {
		t.Errorf("a header line was injected: %q", got)
	}
}

// A handler that sets no Content-Type sends no empty Content-Type line: a body
// gets the type net/http detects from its first 512 bytes, an empty body none.
func TestAdaptNoContentType(t *testing.T) {
	got := adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html><body>hi</body></html>"))
	})
	wantLines(t, got, "content-type", "text/html; charset=utf-8")
	got = adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("plain words"))
	})
	wantLines(t, got, "content-type", "text/plain; charset=utf-8")
	got = adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte{0x00, 0x01, 0x02, 0xff})
	})
	wantLines(t, got, "content-type", "application/octet-stream")
	// An empty value counts as none.
	got = adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "")
		_, _ = w.Write([]byte("x"))
	})
	wantLines(t, got, "content-type", "text/plain; charset=utf-8")
	// An encoded body is not detected.
	got = adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write([]byte("<html>"))
	})
	wantLines(t, got, "content-type", "application/octet-stream")
	// No body: no Content-Type line, in any status.
	for _, code := range []int{0, http.StatusNoContent, http.StatusNotFound} {
		got = adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			if code != 0 {
				w.WriteHeader(code)
			}
		})
		if v, ok := got["content-type"]; ok {
			t.Errorf("status %d, no body: content-type lines = %q, want none", code, v)
		}
	}
	// A type the handler set is used as it is.
	got = adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("<html>"))
	})
	wantLines(t, got, "content-type", "application/json")
}

// A handler key that carries CR, LF or NUL is classified by the name the
// response stores, so "Set-Cookie\r" appends to the cookies like "Set-Cookie".
func TestAdaptHeaderKeyWithControlBytes(t *testing.T) {
	got := adaptHeaderLines(t,
		[][2]string{{"set-cookie", "sid=1"}, {"vary", "Origin"}},
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Set-Cookie\r"] = []string{"x=1"}
			w.Header()["Vary\n"] = []string{"Accept"}
		})
	wantLines(t, got, "set-cookie", "sid=1", "x=1")
	wantLines(t, got, "vary", "Origin", "Accept")
}

// More distinct replaced names than the fixed list holds still replace once.
func TestAdaptManyReplacedNames(t *testing.T) {
	var before [][2]string
	for i := range 12 {
		before = append(before, [2]string{"x-n" + string(rune('a'+i)), "mw"})
	}
	got := adaptHeaderLines(t, before, func(w http.ResponseWriter, _ *http.Request) {
		for i := range 12 {
			w.Header().Set("X-N"+string(rune('a'+i)), "h")
		}
	})
	for _, kv := range before {
		wantLines(t, got, kv[0], "h")
	}
}

// One Content-Type goes out. The handler's wins over a middleware's; with none
// from the handler the middleware's is used and no type is detected.
func TestAdaptOneContentType(t *testing.T) {
	mw := [][2]string{{"content-type", "text/html"}}
	got := adaptHeaderLines(t, mw, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
	wantLines(t, got, "content-type", "text/plain")
	got = adaptHeaderLines(t, mw, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("plain words, which would be detected as text/plain"))
	})
	wantLines(t, got, "content-type", "text/html")
	got = adaptHeaderLines(t, mw, func(_ http.ResponseWriter, _ *http.Request) {})
	wantLines(t, got, "content-type", "text/html")
}

// A handler's Content-Length is not copied: the one line is the length of the
// body that goes out, whatever the handler declared.
func TestAdaptContentLengthNotCopied(t *testing.T) {
	for _, tc := range []struct{ cl, body, want string }{
		{"100", "ok", "2"},
		{"1", "hello", "5"},
		{"5", "hello", "5"},
		{"0", "hello", "5"},
	} {
		got := adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", tc.cl)
			_, _ = w.Write([]byte(tc.body))
		})
		wantLines(t, got, "content-length", tc.want)
	}
}

// A 204 or 304 goes out with no body and no Content-Length (Blob would write
// "content-length: 0"), one Content-Type when there is one, and the handler's
// other headers.
func TestAdaptNoBodyStatuses(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusNotModified} {
		got := adaptHeaderLines(t, [][2]string{{"content-type", "text/html"}}, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", "5")
			w.Header().Set("Etag", `"x"`)
			w.WriteHeader(code)
			_, _ = w.Write([]byte("ignored"))
		})
		wantLines(t, got, "content-type", "text/plain")
		wantLines(t, got, "etag", `"x"`)
		if v, ok := got["content-length"]; ok {
			t.Errorf("status %d: content-length lines = %q, want none", code, v)
		}
		got = adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
		if len(got["content-length"])+len(got["content-type"]) != 0 {
			t.Errorf("status %d, bare: %q, want no content-length and no content-type", code, got)
		}
	}
}

// A HEAD answered by a handler that declares a length and writes no body
// (http.ServeContent, http.ServeFile, an early return on HEAD) carries the
// declared length, not the length of the empty body, for 200 and 206 alike.
func TestAdaptHeadWithDeclaredLength(t *testing.T) {
	got, status := adaptResponse(t, "HEAD", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "100")
	})
	wantLines(t, got, "content-length", "100")
	wantLines(t, got, "content-type", "text/plain")
	if status != http.StatusOK {
		t.Errorf("status %d, want 200", status)
	}
	got, status = adaptResponse(t, "HEAD", [][2]string{{"content-type", "text/html"}}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.Header().Set("Content-Range", "bytes 10-19/100")
		w.WriteHeader(http.StatusPartialContent)
	})
	wantLines(t, got, "content-length", "10")
	wantLines(t, got, "content-range", "bytes 10-19/100")
	wantLines(t, got, "content-type", "text/html") // the middleware's stays: the handler set none
	if status != http.StatusPartialContent {
		t.Errorf("status %d, want 206", status)
	}
	// A declared length that is not a positive number is ignored, and the
	// answer carries the length of the (empty) body.
	for _, cl := range []string{"0", "abc", "-5", "", "99999999999999999999999"} {
		got, _ = adaptResponse(t, "HEAD", nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			if cl != "" {
				w.Header().Set("Content-Length", cl)
			}
		})
		wantLines(t, got, "content-length", "0")
	}
	// A declared length with a leading zero goes out normalised.
	got, _ = adaptResponse(t, "HEAD", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "0100")
	})
	wantLines(t, got, "content-length", "100")
	// A declared length is ignored on the statuses that carry none: a HEAD
	// that declares one and answers 204, 205, 304 or 101 sends no length of
	// its own (204 and 304: none; 205 and 101: only what the engine frames).
	for _, code := range []int{http.StatusNoContent, http.StatusResetContent, http.StatusNotModified, http.StatusSwitchingProtocols} {
		got, _ = adaptResponse(t, "HEAD", nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(code)
		})
		for _, v := range got["content-length"] {
			if v == "100" {
				t.Errorf("HEAD status %d: content-length lines = %q, want the declared 100 ignored", code, got["content-length"])
			}
		}
	}
	// A handler that writes the body on HEAD: the length of that body.
	got, _ = adaptResponse(t, "HEAD", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("hello"))
	})
	wantLines(t, got, "content-length", "5")
	// GET with a declared length and no body: the empty body's length.
	got, _ = adaptResponse(t, "GET", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "100")
	})
	wantLines(t, got, "content-length", "0")
}

// An empty answer with no type says "content-length: 0" (net/http does for a
// handler that writes nothing; without it the std engine frames it as chunked),
// except for the statuses that carry no length.
func TestAdaptEmptyAnswerSaysLengthZero(t *testing.T) {
	for _, code := range []int{0, http.StatusNotFound, http.StatusAccepted} {
		got, _ := adaptResponse(t, "GET", nil, func(w http.ResponseWriter, _ *http.Request) {
			if code != 0 {
				w.WriteHeader(code)
			}
		})
		wantLines(t, got, "content-length", "0")
		if _, ok := got["content-type"]; ok {
			t.Errorf("status %d: content-type lines = %q, want none", code, got["content-type"])
		}
	}
	got, _ := adaptResponse(t, "GET", [][2]string{{"content-type", "text/html"}}, func(http.ResponseWriter, *http.Request) {})
	wantLines(t, got, "content-length", "0")
	wantLines(t, got, "content-type", "text/html")
	for _, code := range []int{http.StatusNoContent, http.StatusResetContent, http.StatusNotModified} {
		got, _ = adaptResponse(t, "GET", nil, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
		if v, ok := got["content-length"]; ok {
			t.Errorf("status %d: content-length lines = %q, want none", code, v)
		}
	}
}

// Transfer-Encoding is not copied: the engine frames the body it sends.
func TestAdaptTransferEncodingNotCopied(t *testing.T) {
	got := adaptHeaderLines(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Transfer-Encoding", "chunked")
		_, _ = w.Write([]byte("hello"))
	})
	if v, ok := got["transfer-encoding"]; ok {
		t.Errorf("transfer-encoding lines = %q, want none", v)
	}
	wantLines(t, got, "content-length", "5")
}

// ---- from bridge_test.go ----

func TestAdapt(t *testing.T) {
	stdHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello from stdlib"))
	})

	adapted := Adapt(stdHandler)

	s, rw := newTestStream("GET", "/bridge")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	if string(rw.body) != "hello from stdlib" {
		t.Fatalf("expected 'hello from stdlib', got '%s'", string(rw.body))
	}
}

func TestAdaptFunc(t *testing.T) {
	adapted := AdaptFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("func"))
	})

	s, rw := newTestStream("GET", "/funcbridge")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if string(rw.body) != "func" {
		t.Fatalf("expected 'func', got '%s'", string(rw.body))
	}
}

func TestAdaptWithHeaders(t *testing.T) {
	stdHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Custom") != "test" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	adapted := Adapt(stdHandler)

	s, rw := newTestStream("GET", "/bridge-headers")
	s.Headers = append(s.Headers, [2]string{"x-custom", "test"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
}

func TestAdaptContentLengthValidation(t *testing.T) {
	stdHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Negative or invalid content-length should not crash.
		if r.ContentLength < 0 {
			t.Fatal("content-length should not be negative")
		}
		w.WriteHeader(http.StatusOK)
	})

	adapted := Adapt(stdHandler)

	// Test with negative content-length.
	s, rw := newTestStream("POST", "/cl-neg")
	s.Headers = append(s.Headers, [2]string{"content-length", "-1"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
}

func TestAdaptContentLengthInvalid(t *testing.T) {
	stdHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Invalid content-length should result in 0 (default).
		if r.ContentLength != 0 {
			t.Fatalf("expected 0 for invalid CL, got %d", r.ContentLength)
		}
		w.WriteHeader(http.StatusOK)
	})

	adapted := Adapt(stdHandler)

	s, rw := newTestStream("POST", "/cl-invalid")
	s.Headers = append(s.Headers, [2]string{"content-length", "notanumber"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
}

func TestBridgeResponseBufferCap(t *testing.T) {
	w := &bridgeResponseWriter{}
	w.code = http.StatusOK

	// Write data below the cap — should succeed.
	data := make([]byte, 1024)
	_, err := w.Write(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify the cap constant is 100MB.
	if maxBridgeResponseBytes != 100<<20 {
		t.Fatalf("expected 100MB cap, got %d", maxBridgeResponseBytes)
	}
}

func TestBridgeResponseOverflow(t *testing.T) {
	w := &bridgeResponseWriter{}
	w.code = http.StatusOK

	// Write exactly maxBridgeResponseBytes to fill the buffer.
	chunk := make([]byte, 1<<20) // 1 MB
	for range 100 {
		_, err := w.Write(chunk)
		if err != nil {
			t.Fatalf("unexpected error at fill: %v", err)
		}
	}

	// Buffer is now at 100MB. One more byte should fail.
	_, err := w.Write([]byte{0x01})
	if err == nil {
		t.Fatal("expected error when exceeding maxBridgeResponseBytes")
	}
	if err != errBridgeResponseTooLarge {
		t.Fatalf("expected errBridgeResponseTooLarge, got %v", err)
	}
}

// The request Adapt and AdaptFunc build carries the connection's peer address
// in RemoteAddr (celeris#1545), as net/http sets it on a server request. The
// address is the TCP peer: a client address the proxy middleware resolved
// (SetClientIP) does not replace it.
func TestAdaptRequestFields1545(t *testing.T) {
	const peer = "192.0.2.7:51234"
	type seen struct {
		remote, proto, rawQuery string
		major, minor            int
		bodyNil, tlsNil         bool
		length                  int64
	}
	var got seen
	record := func(_ http.ResponseWriter, r *http.Request) {
		got = seen{
			remote: r.RemoteAddr, proto: r.Proto, rawQuery: r.URL.RawQuery,
			major: r.ProtoMajor, minor: r.ProtoMinor,
			bodyNil: r.Body == nil, tlsNil: r.TLS == nil, length: r.ContentLength,
		}
		if r.Body != nil {
			_ = r.Body.Close()
		}
	}
	for _, tc := range []struct {
		name  string
		adapt func(http.HandlerFunc) HandlerFunc
	}{
		{"Adapt", func(h http.HandlerFunc) HandlerFunc { return Adapt(h) }},
		{"AdaptFunc", AdaptFunc},
	} {
		for _, proto := range []uint8{1, 2} {
			t.Run(tc.name+"/h"+string(rune('0'+proto)), func(t *testing.T) {
				got = seen{}
				s, _ := newTestStream("GET", "/items/7?a=1")
				defer s.Release()
				s.RemoteAddr = peer
				s.SetProtoMajor(proto)
				c := acquireContext(s)
				defer releaseContext(c)
				c.SetClientIP("203.0.113.9")
				c.handlers = []HandlerFunc{tc.adapt(record)}
				if err := c.Next(); err != nil {
					t.Fatal(err)
				}
				if got.remote != peer {
					t.Errorf("RemoteAddr = %q, want the peer %q", got.remote, peer)
				}
				if c.ClientIP() != "203.0.113.9" {
					t.Fatalf("ClientIP = %q, the test needs the override in place", c.ClientIP())
				}
				if got.rawQuery != "a=1" {
					t.Errorf("RawQuery = %q, want a=1", got.rawQuery)
				}
				wantProto, wantMajor := "HTTP/1.1", 1
				wantMinor := 1
				if proto == 2 {
					wantProto, wantMajor, wantMinor = "HTTP/2.0", 2, 0
				}
				if got.proto != wantProto || got.major != wantMajor || got.minor != wantMinor {
					t.Errorf("Proto = %q %d.%d, want %q %d.%d", got.proto, got.major, got.minor, wantProto, wantMajor, wantMinor)
				}
				if got.bodyNil {
					t.Error("Body is nil on a request without a body; net/http gives http.NoBody")
				}
				if !got.tlsNil {
					t.Error("TLS is set; the bridge does not see the connection's TLS state")
				}
				if got.length != 0 {
					t.Errorf("ContentLength = %d, want 0", got.length)
				}
			})
		}
	}
}

// A connection with no peer address gives an empty RemoteAddr, not a made-up one.
func TestAdaptRemoteAddrEmptyWithoutPeer1545(t *testing.T) {
	got := "unset"
	s, _ := newTestStream("GET", "/x")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	c.handlers = []HandlerFunc{Adapt(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.RemoteAddr }))}
	if err := c.Next(); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("RemoteAddr = %q, want empty", got)
	}
}

// ---- from stdlib_declared_976_test.go ----

// celeris#889 item 25, the ToHandler sibling of the std bridge's check: a
// Content-Length over the 100 MB ToHandler body cap is refused with 413 before
// the body is read (it used to be buffered to the cap first), and on HTTP/1 the
// answer says Connection: close, as the body is left unread.

type countedBody976 struct {
	r     io.Reader
	reads int
}

func (b *countedBody976) Read(p []byte) (int, error) { b.reads++; return b.r.Read(p) }
func (b *countedBody976) Close() error               { return nil }

func TestToHandlerDeclaredLengthDecidesBeforeTheRead976(t *testing.T) {
	for _, major := range []int{1, 2} {
		for _, tc := range []struct {
			name      string
			cl        int64
			body      int
			status    int
			wantReads bool
			ran       bool
		}{
			{"declared-over", maxToHandlerBodySize + 1, 0, 413, false, false},
			{"declared-far-over", 1 << 40, 0, 413, false, false},
			{"declared-at-cap", maxToHandlerBodySize, 3, 200, true, true},
			{"declared-small", 3, 3, 200, true, true},
			{"unknown-length", -1, 3, 200, true, true},
		} {
			name := tc.name
			t.Run(map[int]string{1: "h1-", 2: "h2-"}[major]+name, func(t *testing.T) {
				ran := false
				h := ToHandler(func(c *Context) error { ran = true; return c.String(200, "ok") })
				body := &countedBody976{r: bytes.NewReader(make([]byte, tc.body))}
				req := httptest.NewRequest(http.MethodPost, "/", nil)
				req.Body, req.ContentLength, req.ProtoMajor = body, tc.cl, major
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != tc.status || ran != tc.ran {
					t.Fatalf("status %d (handler ran: %v), want %d (%v)", rec.Code, ran, tc.status, tc.ran)
				}
				if (body.reads > 0) != tc.wantReads {
					t.Fatalf("the body was read %d times, want reads: %v", body.reads, tc.wantReads)
				}
				if tc.status == 413 {
					if got, want := rec.Header().Get("Connection") == "close", major == 1; got != want {
						t.Fatalf("Connection: close = %v on HTTP/%d, want %v", got, major, want)
					}
				}
			})
		}
	}
}

// ---- from stdlib_lazy_889_test.go ----

// celeris#889 item 24 for ToHandler: the stream's context is bound to the
// request's (celeris#949) only when the handler asks for c.Context(), and the
// binding is removed when the request ends.

// parentCtx889 is a request context that counts registrations made through
// context.AfterFunc, which is what binding a stream's context to it is.
type parentCtx889 struct {
	context.Context
	registered atomic.Int32
	stopped    atomic.Int32
}

// Value hides the embedded context's cancelCtx from the context package, which
// would otherwise register a child with it directly and never call AfterFunc.
func (p *parentCtx889) Value(any) any { return nil }

func (p *parentCtx889) AfterFunc(f func()) (stop func() bool) {
	p.registered.Add(1)
	inner := context.AfterFunc(p.Context, f)
	return func() bool {
		p.stopped.Add(1)
		return inner()
	}
}

func newParent889() (*parentCtx889, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	return &parentCtx889{Context: ctx}, cancel
}

func TestToHandlerBindsContextOnlyWhenAsked889(t *testing.T) {
	for _, major := range []int{1, 2} {
		for _, asks := range []bool{false, true} {
			name := map[int]string{1: "h1-", 2: "h2-"}[major] + map[bool]string{false: "never-asks", true: "asks"}[asks]
			t.Run(name, func(t *testing.T) {
				h := ToHandler(func(c *Context) error {
					if asks {
						_ = c.Context().Err()
					}
					return c.String(200, "ok")
				})
				parent, cancel := newParent889()
				defer cancel()
				req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(parent)
				req.ProtoMajor = major
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				want := int32(0)
				if asks {
					want = 1 // ToHandler binds on HTTP/1 as well
				}
				if got := parent.registered.Load(); got != want {
					t.Fatalf("registrations on the request's context = %d, want %d", got, want)
				}
				if got := parent.stopped.Load(); got != want {
					t.Fatalf("removals at the end of the request = %d, want %d", got, want)
				}
			})
		}
	}
}

// The lazy binding still ends c.Context() with the request's context.
func TestToHandlerContextEndsWithTheRequest889(t *testing.T) {
	parent, cancel := newParent889()
	defer cancel()
	got := make(chan error, 1)
	h := ToHandler(func(c *Context) error {
		ctx := c.Context()
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
		select {
		case <-ctx.Done():
			got <- ctx.Err()
		case <-time.After(5 * time.Second):
			got <- errors.New("c.Context() did not end with the request's context")
		}
		return c.String(200, "ok")
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(parent)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("Err = %v, want context.Canceled", err)
	}
	// And one asked for after the request's context ended.
	parent2, cancel2 := newParent889()
	cancel2()
	var err2 error
	h = ToHandler(func(c *Context) error { err2 = c.Context().Err(); return c.String(200, "ok") })
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil).WithContext(parent2))
	if !errors.Is(err2, context.Canceled) {
		t.Fatalf("context asked for after the request's ended: Err = %v, want context.Canceled", err2)
	}
}

// celeris#889 item 36, premise for ToHandler: its body cap (100 MB) is far
// above the 256 KiB net/http drains from an unread body, so a body refused by
// its declared length is never one the server waits for: the connection ends
// with the answer, though the client holds its socket open.
func TestToHandlerEarly413EndsTheConnection889(t *testing.T) {
	srv := httptest.NewServer(ToHandler(func(c *Context) error { return c.String(200, "ok") }))
	defer srv.Close()
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(conn, "POST /x HTTP/1.1\r\nHost: t\r\nContent-Length: 104857601\r\n\r\n")
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 413") {
		t.Fatalf("status %q, err %v, want 413", status, err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.Copy(io.Discard, br); err != nil {
		t.Fatalf("the connection stayed open after the 413: %v", err)
	}
}

// ---- from stdlib_writers_1712_test.go ----

// celeris#1712: the three places ToHandler copies a handler's fields to
// net/http (an answer written with the response, the same through the guard a
// StreamWriter or Detach puts in front of net/http's writer, and a streamed
// header) leave out the connection fields over HTTP/2 and copy everything over
// HTTP/1. None of the handlers of the wire tests reaches the guarded answer (a
// Blob after StreamWriter or Detach does not answer the way the other modes
// do), so this drives the writer directly.
func TestToHandlerWritersGateOnTheProtocol1712(t *testing.T) {
	fields := [][2]string{{"content-type", "text/plain"}, {"te", "gzip"}, {"keep-alive", "timeout=5"}, {"proxy-connection", "keep-alive"},
		{"upgrade", "websocket"}, {"transfer-encoding", "chunked"}, {"connection", "x-hop"}, {"x-hop", "1"}, {"x-keep", "1"}}
	for _, proto := range []uint8{1, 2} {
		for _, path := range []string{"WriteResponse", "WriteResponse guarded", "WriteHeader guarded"} {
			t.Run(fmt.Sprintf("HTTP%d/%s", proto, path), func(t *testing.T) {
				rec := httptest.NewRecorder()
				rw := &toStdlibResponseWriter{w: rec}
				s := stream.NewStream(1)
				defer s.Release()
				s.SetProtoMajor(proto)
				var err error
				switch path {
				case "WriteResponse":
					err = rw.WriteResponse(s, 200, fields, []byte("ok"))
				case "WriteResponse guarded":
					rw.escape()
					if _, ok := rw.w.(*toStdlibGuarded); !ok {
						t.Fatalf("the writer is %T, want the guard", rw.w)
					}
					err = rw.WriteResponse(s, 200, fields, []byte("ok"))
				default:
					rw.escape()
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
					for k, v := range want {
						if !slices.Equal(got[k], v) {
							t.Errorf("HTTP/1: %s = %q, want %q", k, got[k], v)
						}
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
