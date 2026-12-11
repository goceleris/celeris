package conn

import (
	"slices"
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
