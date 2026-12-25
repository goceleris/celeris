package conn

import (
	"slices"
	"strings"
	"testing"
)

// celeris#1811: the bytes the HTTP/1 writer puts out for a header list, with a
// content-type or content-length named twice and without. The date line, which
// moves, is left out.
func TestH1OneContentTypeAndLengthBytes1811(t *testing.T) {
	const ct, cl = "content-type", "content-length"
	large := strings.Repeat("a", 9000)
	for _, tc := range []struct {
		name      string
		head      bool
		keepAlive bool
		status    int
		headers   [][2]string
		body      string
		want      string
		closes    bool
	}{
		{
			name: "each once", keepAlive: true, status: 200,
			headers: [][2]string{{ct, "text/plain"}, {cl, "2"}, {"x-a", "1"}, {"cache-control", "no-store"}},
			body:    "ok",
			want:    "HTTP/1.1 200 OK\r\ncontent-type: text/plain\r\ncontent-length: 2\r\nx-a: 1\r\ncache-control: no-store\r\n\r\nok",
		},
		{
			name: "both twice", keepAlive: true, status: 200,
			headers: [][2]string{{ct, "text/plain"}, {cl, "2"}, {"x-a", "1"}, {ct, "text/csv"}, {cl, "100000"}, {"vary", "origin"}},
			body:    "ok",
			want:    "HTTP/1.1 200 OK\r\ncontent-length: 2\r\nx-a: 1\r\ncontent-type: text/csv\r\nvary: origin\r\n\r\nok",
		},
		{
			name: "type twice, a cached one first", keepAlive: true, status: 201,
			headers: [][2]string{{ct, "application/json"}, {cl, "2"}, {ct, "application/problem+json"}},
			body:    "{}",
			want:    "HTTP/1.1 201 Created\r\ncontent-length: 2\r\ncontent-type: application/problem+json\r\n\r\n{}",
		},
		{
			name: "the handler's type is a cached one", keepAlive: true, status: 200,
			headers: [][2]string{{ct, "text/plain"}, {cl, "2"}, {ct, "application/json"}},
			body:    "{}",
			want:    "HTTP/1.1 200 OK\r\ncontent-length: 2\r\ncontent-type: application/json\r\n\r\n{}",
		},
		{
			name: "length twice", keepAlive: true, status: 404,
			headers: [][2]string{{ct, "text/plain"}, {cl, "2"}, {"x-a", "1"}, {cl, "100000"}},
			body:    "no",
			want:    "HTTP/1.1 404 Not Found\r\ncontent-type: text/plain\r\ncontent-length: 2\r\nx-a: 1\r\n\r\nno",
		},
		{
			name: "HEAD with no body keeps the declared length", head: true, keepAlive: true, status: 200,
			headers: [][2]string{{ct, "text/plain"}, {cl, "0"}, {cl, "4096"}},
			want:    "HTTP/1.1 200 OK\r\ncontent-type: text/plain\r\ncontent-length: 4096\r\n\r\n",
		},
		{
			name: "HEAD with a body keeps the body's", head: true, keepAlive: true, status: 200,
			headers: [][2]string{{ct, "text/plain"}, {cl, "2"}, {cl, "4096"}},
			body:    "ok",
			want:    "HTTP/1.1 200 OK\r\ncontent-type: text/plain\r\ncontent-length: 2\r\n\r\n",
		},
		{
			name: "the handler closes", keepAlive: true, status: 200,
			headers: [][2]string{{ct, "text/plain"}, {cl, "2"}, {"connection", "close"}, {cl, "9"}},
			body:    "ok",
			want:    "HTTP/1.1 200 OK\r\ncontent-type: text/plain\r\ncontent-length: 2\r\nconnection: close\r\n\r\nok",
			closes:  true,
		},
		{
			name: "the connection is closing", status: 200,
			headers: [][2]string{{ct, "text/plain"}, {cl, "2"}, {ct, "text/csv"}},
			body:    "ok",
			want:    "HTTP/1.1 200 OK\r\ncontent-length: 2\r\ncontent-type: text/csv\r\nconnection: close\r\n\r\nok",
			closes:  true,
		},
		// The list with one of each is two long and does not start with the
		// type: its first field keeps its name (x-a is not a content-type).
		{
			name: "HEAD, two lengths and a field with a type's value", head: true, keepAlive: true, status: 200,
			headers: [][2]string{{"x-a", "application/json"}, {cl, "1000"}, {cl, "2000"}},
			want:    "HTTP/1.1 200 OK\r\ncontent-length: 1000\r\nx-a: application/json\r\n\r\n",
		},
		{
			name: "204, two lengths and a field with a type's value", keepAlive: true, status: 204,
			headers: [][2]string{{"x-a", "application/json"}, {cl, "1000"}, {cl, "2000"}},
			want:    "HTTP/1.1 204 No Content\r\ncontent-length: 1000\r\nx-a: application/json\r\n\r\n",
		},
		{
			name: "304, two lengths and a field with a type's value", keepAlive: true, status: 304,
			headers: [][2]string{{"x-a", "application/json"}, {cl, "1000"}, {cl, "2000"}},
			want:    "HTTP/1.1 304 Not Modified\r\ncontent-length: 1000\r\nx-a: application/json\r\n\r\n",
		},
		{
			name: "a body written on its own", keepAlive: true, status: 200,
			headers: [][2]string{{ct, "text/plain"}, {cl, "9000"}, {cl, "1"}},
			body:    large,
			want:    "HTTP/1.1 200 OK\r\ncontent-type: text/plain\r\ncontent-length: 9000\r\n\r\n" + large,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out []byte
			write := func(b []byte) { out = append(out, b...) }
			a := &h1ResponseAdapter{isHEAD: tc.head, keepAlive: tc.keepAlive, write: write, writeBody: write}
			in := slices.Clone(tc.headers)
			// Twice on one adapter: the second response of a connection is
			// built in the buffer the first one used.
			for i := range 2 {
				out = out[:0]
				if err := a.WriteResponse(nil, tc.status, tc.headers, []byte(tc.body)); err != nil {
					t.Fatal(err)
				}
				var got strings.Builder
				head, body, _ := strings.Cut(string(out), "\r\n\r\n")
				for line := range strings.SplitSeq(head, "\r\n") {
					if !strings.HasPrefix(strings.ToLower(line), "date:") {
						got.WriteString(line + "\r\n")
					}
				}
				got.WriteString("\r\n" + body)
				if got.String() != tc.want {
					t.Errorf("response %d:\n got %q\nwant %q", i+1, got.String(), tc.want)
				}
			}
			if a.keepAlive == tc.closes {
				t.Errorf("keepAlive = %v, want %v", a.keepAlive, !tc.closes)
			}
			if !slices.Equal(in, tc.headers) {
				t.Errorf("the caller's headers were changed: %q", tc.headers)
			}
		})
	}
}
