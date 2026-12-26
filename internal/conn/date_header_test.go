package conn

// The Date field of an HTTP/1.1 response is an HTTP-date, which says GMT
// (RFC 9110 sections 5.6.7 and 6.6.1). A response has one of them, and the
// handler's takes the writer's place.

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func dateFields(head string) (values []string) {
	for _, line := range strings.Split(head, "\r\n") {
		if name, value, ok := strings.Cut(line, ": "); ok && strings.EqualFold(name, "date") {
			values = append(values, value)
		}
	}
	return values
}

func checkHTTPDate(t *testing.T, what, head string) {
	t.Helper()
	got := dateFields(head)
	if len(got) != 1 {
		t.Errorf("%s: %d date lines in %q", what, len(got), head)
		return
	}
	if !strings.HasSuffix(got[0], " GMT") {
		t.Errorf("%s: date %q does not end in GMT", what, got[0])
	}
	if _, err := http.ParseTime(got[0]); err != nil {
		t.Errorf("%s: http.ParseTime(%q): %v", what, got[0], err)
	}
}

func TestCachedDateIsGMT(t *testing.T) {
	for name, p := range map[string]*atomic.Pointer[[]byte]{
		"date":       &cachedDatePtr,
		"200":        &cachedStatus200DatePtr,
		"200 json":   &cachedStatus200DateCTJSONPtr,
		"200 plain":  &cachedStatus200DateCTPlainPtr,
		"200 html":   &cachedStatus200DateCTHTMLPtr,
		"200 xml":    &cachedStatus200DateCTXMLPtr,
		"200 binary": &cachedStatus200DateCTOctetPtr,
	} {
		checkHTTPDate(t, name, string(*p.Load()))
	}
}

// The fallback runs only before the cache is filled. The ticker stores a
// pointer and never nil, so a pointer still nil after the call says the call
// found none.
func TestFallbackDateIsGMT(t *testing.T) {
	defer updateCachedDate()
	for name, appendDate := range map[string]func([]byte) []byte{
		"date": appendCachedDate,
		"200":  appendCachedStatus200Date,
	} {
		ran := false
		for range 100 {
			cachedStatus200DatePtr.Store(nil)
			cachedDatePtr.Store(nil)
			head := string(appendDate(nil))
			if cachedDatePtr.Load() == nil && cachedStatus200DatePtr.Load() == nil {
				checkHTTPDate(t, name, head)
				ran = true
				break
			}
		}
		if !ran {
			t.Errorf("%s: the fallback did not run", name)
		}
	}
}

// The head of a file answer is written over when the handler's list names
// content-type twice; the handler's date must survive that once.
func TestFileHeadHasTheHandlersDate(t *testing.T) {
	const own = "Tue, 15 Nov 1994 08:12:31 GMT"
	for name, headers := range map[string][][2]string{
		"alone":                  {{"date", own}},
		"before two types":       {{"date", own}, {"content-type", "a/b"}, {"content-type", "c/d"}},
		"between two types":      {{"content-type", "a/b"}, {"date", own}, {"content-type", "c/d"}},
		"after two types":        {{"content-type", "a/b"}, {"content-type", "c/d"}, {"date", own}},
		"twice":                  {{"date", "x"}, {"x-a", "1"}, {"date", own}},
		"twice around two types": {{"content-type", "a/b"}, {"date", "x"}, {"content-type", "c/d"}, {"date", own}},
	} {
		a := &h1ResponseAdapter{keepAlive: true}
		for _, status := range []int{200, 404} {
			head := string(a.appendFileResponseHead(nil, status, headers, 3))
			if got := dateFields(head); len(got) != 1 || got[0] != own {
				t.Errorf("%s, %d: date lines %q in %q", name, status, got, head)
			}
			if !strings.HasPrefix(head, "HTTP/1.1 ") || !strings.HasSuffix(head, "\r\ncontent-length: 3\r\n\r\n") {
				t.Errorf("%s, %d: broken head %q", name, status, head)
			}
			if n := strings.Count(head, "\r\ncontent-type: "); n > 1 {
				t.Errorf("%s, %d: %d content-type lines in %q", name, status, n, head)
			}
			lines := strings.Split(strings.TrimSuffix(head, "\r\n\r\n"), "\r\n")
			for _, line := range lines[1:] {
				if !strings.Contains(line, ": ") {
					t.Errorf("%s, %d: broken line %q in %q", name, status, line, head)
				}
			}
		}
	}
}

// A caller's header names reach the writers as given (StreamWriter.WriteHeader,
// Context.SetResponseHeaders): a Date in any case is the handler's, and the
// response still has one.
func TestHandlersDateInAnyCase(t *testing.T) {
	const own = "Tue, 15 Nov 1994 08:12:31 GMT"
	whole := func(isHEAD bool, extra ...[2]string) func([][2]string) string {
		return func(headers [][2]string) string {
			var out []byte
			a := &h1ResponseAdapter{keepAlive: true, isHEAD: isHEAD}
			a.write = func(b []byte) { out = append(out, b...) }
			if err := a.WriteResponse(nil, 200, append(append([][2]string{}, headers...), extra...), nil); err != nil {
				t.Fatal(err)
			}
			return string(out)
		}
	}
	streamed := func(isHEAD bool, extra ...[2]string) func([][2]string) string {
		return func(headers [][2]string) string {
			var out []byte
			a := &h1ResponseAdapter{keepAlive: true, isHEAD: isHEAD}
			a.write = func(b []byte) { out = append(out, b...) }
			if err := a.WriteHeader(nil, 200, append(append([][2]string{}, headers...), extra...)); err != nil {
				t.Fatal(err)
			}
			return string(out)
		}
	}
	length := [2]string{"content-length", "3"}
	writers := map[string]func([][2]string) string{
		"whole": whole(false),
		// With one date field this is a list of two that ends in content-length.
		"whole, a length last": whole(false, length),
		"file": func(headers [][2]string) string {
			a := &h1ResponseAdapter{keepAlive: true}
			return string(a.appendFileResponseHead(nil, 200, headers, 3))
		},
		"stream":             streamed(false),
		"stream HEAD":        streamed(true),
		"stream HEAD length": streamed(true, length),
	}
	for name, headers := range map[string][][2]string{
		"Date":           {{"Date", own}},
		"DATE":           {{"DATE", own}},
		"dAtE":           {{"dAtE", own}},
		"Date then date": {{"Date", "x"}, {"date", own}},
		"date then DATE": {{"date", "x"}, {"DATE", own}},
		"Date twice":     {{"Date", "x"}, {"x-a", "1"}, {"Date", own}},
	} {
		for writer, write := range writers {
			head := write(headers)
			if got := dateFields(head); len(got) != 1 || got[0] != own {
				t.Errorf("%s, %s: date lines %q in %q", writer, name, got, head)
			}
		}
	}
	// Four letters that are not the name leave the engine's date where it was.
	for _, other := range []string{"datf", "Dave", "vary", "ETag", "dat_"} {
		for writer, write := range writers {
			head := write([][2]string{{other, own}})
			if got := dateFields(head); len(got) != 1 || got[0] == own {
				t.Errorf("%s, %s: date lines %q in %q", writer, other, got, head)
			}
			if !strings.Contains(head, "\r\n"+other+": "+own+"\r\n") {
				t.Errorf("%s: the %s field is missing from %q", writer, other, head)
			}
		}
	}
}
