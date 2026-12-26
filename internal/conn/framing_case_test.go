package conn

// A Content-Length the handler spelt with a capital (Context.SetResponseHeaders)
// is matched like the lower-case one: the head carries the writer's length, and
// one of them.

import (
	"slices"
	"strings"
	"testing"
)

func fieldValues(head, name string) (values []string) {
	for _, line := range strings.Split(head, "\r\n") {
		if n, value, ok := strings.Cut(line, ": "); ok && strings.EqualFold(n, name) {
			values = append(values, value)
		}
	}
	return values
}

type framingCase struct {
	name          string
	head, file    bool
	status        int // 200 unless set
	headers       [][2]string
	body          string
	length, ctype []string // the values on the wire; ctype nil: not asked
}

func (c framingCase) write(t *testing.T) string {
	t.Helper()
	status := c.status
	if status == 0 {
		status = 200
	}
	var out []byte
	a := &h1ResponseAdapter{keepAlive: true, isHEAD: c.head}
	a.write = func(b []byte) { out = append(out, b...) }
	headers := slices.Clone(c.headers)
	if c.file {
		return string(a.appendFileResponseHead(nil, status, headers, int64(len(c.body))))
	}
	if err := a.WriteResponse(nil, status, headers, []byte(c.body)); err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(out), "\r\n\r\n")
	return head + "\r\n\r\n"
}

func (c framingCase) check(t *testing.T) {
	t.Helper()
	head := c.write(t)
	if got := fieldValues(head, "content-length"); !slices.Equal(got, c.length) {
		t.Errorf("%s: content-length %q, want %q, in %q", c.name, got, c.length, head)
	}
	if got := fieldValues(head, "content-type"); c.ctype != nil && !slices.Equal(got, c.ctype) {
		t.Errorf("%s: content-type %q, want %q, in %q", c.name, got, c.ctype, head)
	}
}

func TestOneContentLengthInAnyCase(t *testing.T) {
	ct, own := [2]string{"content-type", "text/plain"}, [2]string{"content-length", "2"}
	one := func(v string) []string { return []string{v} }
	for _, v := range []string{"2", "9", "1"} { // the body's, longer, shorter
		cl := [2]string{"Content-Length", v}
		for _, c := range []framingCase{
			{name: "whole", headers: [][2]string{ct, own, cl}, body: "ok", length: one("2")},
			{name: "a list of two the handler's length leads", headers: [][2]string{cl, own}, body: "ok", length: one("2")},
			{name: "no body, the length alone", headers: [][2]string{cl}, length: one("0")},
			{name: "no body, a type and the length", headers: [][2]string{ct, {"CONTENT-LENGTH", v}}, length: one("0")},
			{name: "HEAD", head: true, headers: [][2]string{ct, own, cl}, body: "ok", length: one("2")},
			// A HEAD with no body keeps the declared length, as with a
			// lower-case name.
			{name: "HEAD, no body", head: true, headers: [][2]string{cl}, length: one(v)},
			{name: "HEAD, an empty Blob", head: true, headers: [][2]string{ct, {"content-length", "0"}, cl}, length: one(v)},
			// A status the writer adds no length to leaves the field.
			{name: "304", status: 304, headers: [][2]string{cl}, length: one(v)},
			{name: "file", file: true, headers: [][2]string{ct, cl}, body: "abc", length: one("3")},
			{name: "file HEAD", file: true, head: true, headers: [][2]string{cl, ct}, body: "abc", length: one("3")},
			// Another field is neither lost nor renamed.
			{name: "another field", headers: [][2]string{{"x-a", "application/json"}, own, cl}, body: "ok", length: one("2"), ctype: []string{}},
		} {
			c.name += ", " + v
			c.check(t)
			head := c.write(t)
			if c.headers[0][0] == "x-a" && !strings.Contains(head, "\r\nx-a: application/json\r\n") {
				t.Errorf("%s: x-a is missing from %q", c.name, head)
			}
		}
	}
}

// Names of the same lengths that are others go out as they are.
func TestOtherNamesOfThoseLengthsStay(t *testing.T) {
	headers := [][2]string{
		{"content-type", "text/plain"}, {"content-length", "2"},
		{"x-request-id", "1"}, {"Cache-Status", "hit"}, {"Accept-Charset", "utf-8"},
	}
	head := framingCase{headers: headers, body: "ok"}.write(t)
	for _, line := range []string{"x-request-id: 1", "Cache-Status: hit", "Accept-Charset: utf-8", "content-length: 2", "content-type: text/plain"} {
		if !strings.Contains(head, "\r\n"+line+"\r\n") {
			t.Errorf("%q is missing from %q", line, head)
		}
	}
}

// The heads of a stream, as they are: no length on a chunked head, and a
// HEAD's keeps the one the caller declared, under the caller's name.
func TestStreamHeadContentLengthInAnyCase(t *testing.T) {
	for _, isHEAD := range []bool{false, true} {
		var out []byte
		a := &h1ResponseAdapter{keepAlive: true, isHEAD: isHEAD}
		a.write = func(b []byte) { out = append(out, b...) }
		if err := a.WriteHeader(nil, 200, [][2]string{{"Content-Length", "9"}}); err != nil {
			t.Fatal(err)
		}
		want := []string{}
		if isHEAD {
			want = []string{"9"}
		}
		if got := fieldValues(string(out), "content-length"); !slices.Equal(got, want) {
			t.Errorf("HEAD %v: content-length %q, want %q, in %q", isHEAD, got, want, out)
		}
	}
}
