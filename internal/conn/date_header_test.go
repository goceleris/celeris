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
