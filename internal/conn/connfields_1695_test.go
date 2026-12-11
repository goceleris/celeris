package conn

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/http2/hpack"
)

// celeris#1695: what the HTTP/2 writer leaves out of a header block.
func TestEncodeHeadersLeavesOutConnectionFields1695(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in, want [][2]string
	}{
		{
			name: "nothing to leave out",
			in:   [][2]string{{":status", "200"}, {"content-type", "text/plain"}, {"set-cookie", "a=1"}, {"x-upgrade-me", "1"}},
			want: [][2]string{{":status", "200"}, {"content-type", "text/plain"}, {"set-cookie", "a=1"}, {"x-upgrade-me", "1"}},
		},
		{
			name: "each connection-specific field",
			in: [][2]string{{":status", "200"}, {"connection", "close"}, {"keep-alive", "timeout=5"}, {"proxy-connection", "keep-alive"},
				{"transfer-encoding", "chunked"}, {"upgrade", "h2c"}, {"te", "gzip"}, {"x-kept", "1"}},
			want: [][2]string{{":status", "200"}, {"x-kept", "1"}},
		},
		{
			name: "names in any case",
			in: [][2]string{{":status", "200"}, {"Connection", "close"}, {"Keep-Alive", "t"}, {"PROXY-CONNECTION", "x"},
				{"Transfer-Encoding", "chunked"}, {"Upgrade", "h2c"}, {"TE", "gzip"}},
			want: [][2]string{{":status", "200"}},
		},
		{
			name: "te trailers stays",
			in:   [][2]string{{":status", "200"}, {"te", "trailers"}, {"TE", "Trailers"}},
			want: [][2]string{{":status", "200"}, {"te", "trailers"}, {"TE", "Trailers"}},
		},
		{
			name: "te with trailers among others goes",
			in:   [][2]string{{":status", "200"}, {"te", "trailers, deflate"}},
			want: [][2]string{{":status", "200"}},
		},
		{
			name: "a field a connection value names, before and after it",
			in:   [][2]string{{":status", "200"}, {"x-hop", "1"}, {"connection", "close , X-Hop,\tx-other"}, {"X-Other", "2"}, {"x-kept", "3"}},
			want: [][2]string{{":status", "200"}, {"x-kept", "3"}},
		},
		{
			name: "named by the second of two connection fields",
			in:   [][2]string{{":status", "200"}, {"connection", "close"}, {"connection", "x-hop"}, {"x-hop", "1"}},
			want: [][2]string{{":status", "200"}},
		},
		{
			name: "a pseudo-header is never left out",
			in:   [][2]string{{":status", "200"}, {"connection", ":status"}},
			want: [][2]string{{":status", "200"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := slices.Clone(tc.in)
			var enc h2StreamEncoder
			// Twice: the encoder is reused for every response of a connection.
			for range 2 {
				block, err := enc.encodeHeaders(in)
				if err != nil {
					t.Fatal(err)
				}
				var got [][2]string
				dec := hpack.NewDecoder(4096, func(f hpack.HeaderField) { got = append(got, [2]string{f.Name, f.Value}) })
				if _, err := dec.Write(block); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("encoded %q, want %q", got, tc.want)
				}
			}
			if !slices.Equal(in, tc.in) {
				t.Errorf("the caller's headers were changed: %q", in)
			}
		})
	}
}

// celeris#1695: a handler's Connection: close ends the HTTP/1.1 connection.
func TestH1HandlerConnectionCloseClearsKeepAlive1695(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		headers [][2]string
		closes  bool
	}{
		{"close", 200, [][2]string{{"content-type", "text/x"}, {"connection", "close"}}, true},
		{"other case", 200, [][2]string{{"Connection", "Close"}}, true},
		{"in a list", 404, [][2]string{{"connection", "foo,\t CLOSE "}}, true},
		{"second field", 200, [][2]string{{"connection", "foo"}, {"connection", "close"}}, true},
		// The two-header path of WriteResponse, with no content type.
		{"two headers", 200, [][2]string{{"connection", "close"}, {"content-length", "5"}}, true},
		{"keep-alive", 200, [][2]string{{"connection", "keep-alive"}}, false},
		{"not the token", 200, [][2]string{{"connection", "closed, not-close"}}, false},
		{"another field", 200, [][2]string{{"x-connection", "close"}, {"set-cookie", "close"}}, false},
		{"switching protocols", 101, [][2]string{{"connection", "Upgrade, close"}, {"upgrade", "websocket"}}, false},
		{"early hints", 103, [][2]string{{"connection", "close"}}, false},
	} {
		writers := map[string]func(*h1ResponseAdapter) []byte{
			"WriteResponse": func(a *h1ResponseAdapter) []byte {
				var out []byte
				a.write = func(b []byte) { out = append(out, b...) }
				if err := a.WriteResponse(nil, tc.status, tc.headers, []byte("hello")); err != nil {
					t.Fatal(err)
				}
				return out
			},
			"WriteHeader": func(a *h1ResponseAdapter) []byte {
				var out []byte
				a.write = func(b []byte) { out = append(out, b...) }
				if err := a.WriteHeader(nil, tc.status, tc.headers); err != nil {
					t.Fatal(err)
				}
				return out
			},
			"appendFileResponseHead": func(a *h1ResponseAdapter) []byte {
				return a.appendFileResponseHead(nil, tc.status, tc.headers, 5)
			},
		}
		for writer, write := range writers {
			t.Run(tc.name+"/"+writer, func(t *testing.T) {
				a := &h1ResponseAdapter{keepAlive: true}
				in := slices.Clone(tc.headers)
				out := string(write(a))
				if a.keepAlive == tc.closes {
					t.Errorf("keepAlive = %v after %q, want %v", a.keepAlive, tc.headers, !tc.closes)
				}
				head, _, _ := strings.Cut(out, "\r\n\r\n")
				if tc.closes {
					low := strings.ToLower(head + "\r\n")
					if n := strings.Count(low, "\r\nconnection:"); n != 1 || !strings.Contains(low, "\r\nconnection: close\r\n") {
						t.Errorf("want exactly one \"connection: close\" line, head %q", head)
					}
				}
				if !slices.Equal(in, tc.headers) {
					t.Errorf("the caller's headers were changed: %q", tc.headers)
				}
			})
		}
	}
}
