package conn

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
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

// refOmitted is the rule of celeris#1695 written again, apart from the code
// under test: the field name: value is left out of an HTTP/2 block built from
// headers (RFC 9113 section 8.2.2 and RFC 9110 section 7.6.1).
func refOmitted(headers [][2]string, name, value string) bool {
	if name == "" || strings.HasPrefix(name, ":") {
		return false
	}
	switch ln := strings.ToLower(name); ln {
	case "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade":
		return true
	case "te":
		if strings.ToLower(value) != "trailers" {
			return true
		}
	}
	for _, h := range headers {
		if strings.ToLower(h[0]) != "connection" {
			continue
		}
		for _, tok := range strings.Split(h[1], ",") {
			if strings.EqualFold(strings.Trim(tok, " \t"), name) {
				return true
			}
		}
	}
	return false
}

// refEncoder encodes the filtered header list from scratch with the setup the
// writer uses (dynamic table size 0): the bytes encodeHeaders must produce.
type refEncoder struct {
	buf bytes.Buffer
	enc *hpack.Encoder
}

func (r *refEncoder) block(t *testing.T, headers [][2]string) []byte {
	t.Helper()
	if r.enc == nil {
		r.enc = hpack.NewEncoder(&r.buf)
		r.enc.SetMaxDynamicTableSize(0)
	}
	r.buf.Reset()
	for _, h := range headers {
		if refOmitted(headers, h[0], h[1]) {
			continue
		}
		if err := r.enc.WriteField(hpack.HeaderField{Name: h[0], Value: h[1]}); err != nil {
			t.Fatal(err)
		}
	}
	return slices.Clone(r.buf.Bytes())
}

// blocks1695 is the table of header blocks the byte comparison runs over: every
// forbidden name in three letter cases, te with and without trailers, fields a
// connection value names, names that only share a length with a forbidden one,
// each with the field first, in the middle and last.
func blocks1695() map[string][][2]string {
	out := map[string][][2]string{}
	plain := [][2]string{{":status", "200"}, {"content-type", "text/plain"}, {"content-length", "5"}, {"set-cookie", "a=1"}, {"x-kept", "1"}}
	// put returns plain with extra at position pos: 0 first (before :status), 2 in the middle, len(plain) last.
	put := func(pos int, extra ...[2]string) [][2]string {
		h := slices.Clone(plain[:pos])
		h = append(h, extra...)
		return append(h, plain[pos:]...)
	}
	positions := map[string]int{"first": 0, "middle": 2, "last": len(plain)}
	cases := func(label string, f [][2]string) {
		for pn, pos := range positions {
			out[label+"/"+pn] = put(pos, f...)
		}
	}
	cases("none", nil)
	for _, name := range []string{"connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade", "te"} {
		upper := strings.ToUpper(name)
		mixed := strings.ToUpper(name[:1]) + name[1:]
		if i := strings.IndexByte(name, '-'); i > 0 {
			mixed = strings.ToUpper(name[:1]) + name[1:i+1] + strings.ToUpper(name[i+1:i+2]) + name[i+2:]
		}
		for _, n := range []string{name, upper, mixed, strings.ToLower(name[:len(name)-1]) + strings.ToUpper(name[len(name)-1:])} {
			cases("drop "+n, [][2]string{{n, "gzip"}})
		}
	}
	for _, n := range []string{"te", "TE", "Te", "tE"} {
		for _, v := range []string{"trailers", "TRAILERS", "Trailers", "tRaIlErS"} {
			cases("keep "+n+": "+v, [][2]string{{n, v}})
		}
		for _, v := range []string{"gzip", "", "trailer", "trailers, gzip", " trailers", "trailers ", "Trailers,"} {
			cases("drop "+n+": "+v, [][2]string{{n, v}})
		}
	}
	cases("two forbidden", [][2]string{{"Connection", "close"}, {"X-A", "1"}, {"upgrade", "h2c"}})
	cases("named by connection", [][2]string{{"connection", "x-hop, Y-Hop"}, {"x-hop", "1"}, {"Y-HOP", "2"}, {"x-hop-not", "3"}})
	cases("named by connection, name before it", [][2]string{{"x-hop", "1"}, {"Connection", "\tX-HOP "}})
	cases("named by connection, keep-alive and te", [][2]string{{"keep-alive", "t"}, {"TE", "trailers"}, {"connection", "te, keep-alive"}})
	cases("named by connection in two fields", [][2]string{{"connection", "close"}, {"CONNECTION", "x-hop"}, {"x-hop", "1"}})
	cases("connection names a token not present", [][2]string{{"connection", "x-absent, close"}})
	cases("connection names a pseudo-header", [][2]string{{"connection", ":status, content-type"}})
	cases("connection with an empty value", [][2]string{{"connection", ""}, {"x-hop", "1"}})
	cases("empty name kept", [][2]string{{"", "v"}, {"connection", "close"}})
	cases("empty name only", [][2]string{{"", "v"}})
	// Names of the length of a forbidden name that are not forbidden, and lengths around the table's end.
	var near [][2]string
	for _, n := range []string{"ts", "tf", "upgradf", "xupgrade", "connectioo", "keep-alivf", "proxy-connectioo", "transfer-encodinh",
		"x-keep-aliv", "x-proxy-connectio", "etag", "x-transfer-encoding-long-name-31", strings.Repeat("a", 32), strings.Repeat("a", 33),
		strings.Repeat("a", 2), strings.Repeat("a", 7), strings.Repeat("a", 10), strings.Repeat("a", 16), strings.Repeat("a", 17)} {
		near = append(near, [2]string{n, "te"})
	}
	cases("same length, not forbidden", near)
	cases("same length, not forbidden, then forbidden", append(slices.Clone(near), [2]string{"Transfer-Encoding", "chunked"}))
	cases("a forbidden name as a value", [][2]string{{"x-a", "connection"}, {"x-b", "keep-alive"}, {"x-c", "te"}})
	out["only a forbidden field"] = [][2]string{{"connection", "close"}}
	out["only :status"] = [][2]string{{":status", "200"}}
	out["empty block"] = nil
	return out
}

// The block encodeHeaders returns is, byte for byte, the block a fresh encoder
// writes for the header list with the left-out fields removed: for the first
// block of an encoder (which opens with the table size update), for the blocks
// after it, and for an encoder that has already written a block with no left-out
// field, a block with one, or a block of another shape.
func TestEncodeHeadersBytesAgainstReference1695(t *testing.T) {
	warm := [][2]string{{":status", "404"}, {"content-type", "text/html"}, {"x-warm", "1"}}
	warmConn := [][2]string{{":status", "404"}, {"Connection", "close"}, {"x-warm", "1"}}
	for name, in := range blocks1695() {
		t.Run(name, func(t *testing.T) {
			for _, prior := range []struct {
				name   string
				blocks [][][2]string
			}{
				{"first block", nil},
				{"after a clean block", [][][2]string{warm}},
				{"after a block with a left-out field", [][][2]string{warmConn}},
			} {
				var enc h2StreamEncoder
				var ref refEncoder
				for _, w := range prior.blocks {
					got, err := enc.encodeHeaders(w)
					if err != nil {
						t.Fatal(err)
					}
					if want := ref.block(t, w); !bytes.Equal(got, want) {
						t.Fatalf("%s: warm-up block %x, want %x", prior.name, got, want)
					}
				}
				orig := slices.Clone(in)
				// Twice, and then the other shape: the encoder is reused for every response of a connection.
				for i, h := range [][][2]string{in, in, warm, in} {
					got, err := enc.encodeHeaders(h)
					if err != nil {
						t.Fatal(err)
					}
					want := ref.block(t, h)
					if !bytes.Equal(got, want) {
						t.Fatalf("%s, block %d: encoded %x, want %x", prior.name, i, got, want)
					}
				}
				if !slices.Equal(in, orig) {
					t.Errorf("the caller's headers were changed: %q", in)
				}
			}
		})
	}
}

// The block the encoder writes first opens with a table size update, once; a
// block with a left-out field after other fields has it too.
func TestEncodeHeadersFirstBlockKeepsTableSizeUpdate1695(t *testing.T) {
	for _, in := range [][][2]string{
		{{":status", "200"}, {"x-a", "1"}},
		{{":status", "200"}, {"x-a", "1"}, {"connection", "close"}},
		{{"connection", "close"}, {":status", "200"}, {"x-a", "1"}},
	} {
		var enc h2StreamEncoder
		first, err := enc.encodeHeaders(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(first) == 0 || first[0] != 0x20 {
			t.Errorf("first block %x does not open with the table size update 0x20", first)
		}
		second, err := enc.encodeHeaders(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(second) == 0 || second[0] == 0x20 {
			t.Errorf("second block %x opens with a table size update", second)
		}
	}
}

// refMayMatch says whether a name of length n whose first byte is b could be
// matched by strings.EqualFold against one of the six forbidden names: the name
// is that forbidden name with its first byte replaced by b.
func refMayMatch(n int, b byte) bool {
	for _, f := range []string{"te", "upgrade", "connection", "keep-alive", "proxy-connection", "transfer-encoding"} {
		if len(f) == n && strings.EqualFold(string([]byte{b})+f[1:], f) {
			return true
		}
	}
	return false
}

// The inline screen never rejects a forbidden name in any letter case, and
// passes exactly the names whose length and first byte could be one: every
// length 0 to 69 against every first byte 0 to 255.
func TestMayBeConnectionSpecific1695(t *testing.T) {
	for n := range 70 {
		for b := range 256 {
			name := strings.Repeat("x", n)
			if n > 0 {
				name = string([]byte{byte(b)}) + name[1:]
			}
			want := n > 0 && refMayMatch(n, byte(b))
			if got := stream.MayBeConnectionSpecific(name); got != want {
				t.Errorf("length %d, first byte %#02x: screen %v, want %v", n, b, got, want)
			}
		}
	}
	for _, n := range []string{"te", "upgrade", "connection", "keep-alive", "proxy-connection", "transfer-encoding"} {
		// Every letter case of every byte: 2^len names would be too many, so every
		// single byte upper-cased, and the whole name in upper and lower case.
		names := []string{n, strings.ToUpper(n)}
		for i := range n {
			names = append(names, n[:i]+strings.ToUpper(n[i:i+1])+n[i+1:])
		}
		for _, v := range names {
			if !stream.MayBeConnectionSpecific(v) || !stream.ConnectionSpecific(v, "gzip") {
				t.Errorf("%q: screen %v, connectionSpecific %v", v, stream.MayBeConnectionSpecific(v), stream.ConnectionSpecific(v, "gzip"))
			}
		}
	}
	// Names that real blocks carry and that need no call.
	for _, n := range []string{":status", "set-cookie", "expires", "content-encoding", "content-language", "content-type", "content-length", "etag", "date", "server", "vary", "x-request-id"} {
		if stream.MayBeConnectionSpecific(n) {
			t.Errorf("%q passes the screen", n)
		}
	}
	// Non-ASCII characters that EqualFold folds onto ASCII letters change the byte length.
	for _, n := range []string{"\u212Aeep-alive", "tran\u017Fer-encoding", "\u212Ae", "connection\u212A"} {
		if stream.ConnectionSpecific(n, "x") {
			t.Errorf("%q is connection-specific", n)
		}
	}
}
