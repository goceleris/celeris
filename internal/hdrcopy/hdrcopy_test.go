package hdrcopy

import (
	"net/http"
	"slices"
	"testing"
)

// fake keeps lines the way a response does: SetHeader replaces the first line
// of the name and AddHeader appends.
type fake struct{ lines [][2]string }

func (f *fake) SetHeader(k, v string) {
	for i, l := range f.lines {
		if l[0] == k {
			f.lines[i][1] = v
			return
		}
	}
	f.lines = append(f.lines, [2]string{k, v})
}
func (f *fake) AddHeader(k, v string) { f.lines = append(f.lines, [2]string{k, v}) }
func (f *fake) get(k string) (out []string) {
	for _, l := range f.lines {
		if l[0] == k {
			out = append(out, l[1])
		}
	}
	return out
}

func TestCopy(t *testing.T) {
	f := &fake{lines: [][2]string{{"x-a", "mw"}, {"set-cookie", "s=1"}, {"x-keep", "k"}, {"content-type", "text/html"}}}
	h := http.Header{}
	h.Set("X-A", "1")
	h.Add("X-A", "2")
	h.Add("Set-Cookie", "t=2")
	h.Set("Content-Type", "text/plain")
	h["x-a"] = []string{"3"} // same name in another case
	h["Set-Cookie\r"] = []string{"u=3"}
	h["X-Empty"] = nil
	h.Set("Content-Length", "5")
	h.Set("Transfer-Encoding", "chunked")
	ct := Copy(f, h, true)
	if ct != "text/plain" {
		t.Errorf("content type = %q", ct)
	}
	if got := f.get("x-a"); len(got) != 3 || slices.Contains(got, "mw") {
		t.Errorf("x-a = %q, want 1, 2, 3 and no mw", got)
	}
	if got := f.get("set-cookie"); len(got) != 3 || got[0] != "s=1" {
		t.Errorf("set-cookie = %q, want s=1 first and two more", got)
	}
	if got := f.get("x-keep"); !slices.Equal(got, []string{"k"}) {
		t.Errorf("x-keep = %q", got)
	}
	if got := f.get("content-type"); !slices.Equal(got, []string{"text/html"}) {
		t.Errorf("content-type = %q, want the middleware's only (not copied)", got)
	}
	if got := f.get("content-length"); got != nil {
		t.Errorf("content-length = %q, want none (never copied)", got)
	}
	if got := f.get("transfer-encoding"); got != nil {
		t.Errorf("transfer-encoding = %q, want none (never copied)", got)
	}
	if got := f.get("x-empty"); got != nil {
		t.Errorf("x-empty = %q, want none", got)
	}

	// Without takeContentType Content-Type is copied like any name.
	f = &fake{lines: [][2]string{{"content-type", "text/html"}}}
	if ct := Copy(f, http.Header{"Content-Type": {"text/plain"}, "Content-Length": {"5"}}, false); ct != "" {
		t.Errorf("content type = %q, want empty", ct)
	}
	if got := f.get("content-type"); !slices.Equal(got, []string{"text/plain"}) {
		t.Errorf("content-type = %q, want text/plain", got)
	}
	if got := f.get("content-length"); got != nil {
		t.Errorf("content-length = %q, want none", got)
	}
}

func TestAppendOnly(t *testing.T) {
	for _, n := range []string{"set-cookie", "vary", "link", "warning", "www-authenticate", "proxy-authenticate", "via", "server-timing"} {
		if !AppendOnly(n) {
			t.Errorf("%s: not append-only", n)
		}
	}
	for _, n := range []string{"cache-control", "access-control-allow-origin", "x-request-id", "content-type", "allow"} {
		if AppendOnly(n) {
			t.Errorf("%s: append-only", n)
		}
	}
}

func TestLowerKeyNoAllocWhenClean(t *testing.T) {
	if n := testing.AllocsPerRun(100, func() { _ = lowerKey("x-clean-name") }); n != 0 {
		t.Errorf("allocs = %v, want 0", n)
	}
	if got := lowerKey("X-Mixed\r\nCase\x00"); got != "x-mixedcase" {
		t.Errorf("lowerKey = %q", got)
	}
}

func TestCopyDropsHopByHop(t *testing.T) {
	f := &fake{}
	h := http.Header{}
	h.Set("ConNection", "close")
	h.Set("Keep-Alive", "timeout=5")
	h.Set("Proxy-Connection", "keep-alive")
	h.Set("Upgrade", "websocket")
	h.Set("TE", "trailers")
	h.Set("Trailer", "X-Checksum")
	h.Set("X-A", "1")

	Copy(f, h, false)

	for _, name := range []string{"connection", "keep-alive", "proxy-connection", "upgrade", "te", "trailer"} {
		if got := f.get(name); got != nil {
			t.Errorf("%s = %q, want dropped: it belongs to the connection, and HTTP/2 rejects it on a response (RFC 9113 8.2.2)", name, got)
		}
	}
	if got := f.get("x-a"); !slices.Equal(got, []string{"1"}) {
		t.Errorf("x-a = %q, want 1 — an end-to-end header must still be copied", got)
	}
}

func TestHopByHop(t *testing.T) {
	for _, n := range []string{"connection", "keep-alive", "proxy-connection", "upgrade", "te", "trailer", "transfer-encoding"} {
		if !HopByHop(n) {
			t.Errorf("%s: not hop-by-hop", n)
		}
	}
	for _, n := range []string{"content-type", "cache-control", "x-request-id", "proxy-authenticate", "allow"} {
		if HopByHop(n) {
			t.Errorf("%s: hop-by-hop", n)
		}
	}
}
