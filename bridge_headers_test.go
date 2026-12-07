package celeris

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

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
