package conn

import (
	"bytes"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// THROWAWAY, not for merge: the go-benchmark half of the cost read of celeris#1697 (Refs #1695).
// It names no symbol the change adds, so the same file builds on the base, the candidate and the placement control.
//
//	h<n>        encodeHeaders of ":status" plus n ordinary response headers (content-type, content-length, n-2 others).
//	h<n>-conn   the same, with the LAST of the n replaced by "connection: keep-alive" (the longest scan, then the filtered pass).
//	route13     encodeHeaders of exactly the block the cluster cell hdr1695-h2 answers with.
//	prefast     a whole inline WriteResponse on the pre-encoded path (status 200, application/json, content-length): it never
//	            calls encodeHeaders, so what moves here between arms is code placement.
//
// Metric blockB: the bytes of the block (for prefast, of the HEADERS frame). It is the proof of what each arm does.

var hdr1695BenchOthers = [][2]string{
	{"cache-control", "public, max-age=60"},
	{"expires", "Fri, 01 Jan 2027 00:00:00 GMT"},
	{"etag", "\"33a64df551425fcc55e4d42a148795d9\""},
	{"set-cookie", "sid=0123456789abcdef; Path=/; HttpOnly"},
	{"vary", "accept-encoding"},
	{"content-language", "en"},
	{"x-request-id", "7f9c24e8-3b1a-4c1e-9d6f-2a5b8c0d1e2f"},
	{"x-frame-options", "DENY"},
	{"referrer-policy", "no-referrer"},
	{"x-content-type-options", "nosniff"},
	{"last-modified", "Thu, 01 Jan 2026 00:00:00 GMT"},
	{"accept-ranges", "bytes"},
	{"age", "0"},
	{"server", "celeris"},
}

// hdr1695BenchRoute is the header list of the cluster route GET /hdr1695 as Context.Blob hands it to the writer.
var hdr1695BenchRoute = [][2]string{
	{":status", "200"},
	{"content-type", "application/json"},
	{"content-length", "27"},
	{"cache-control", "public, max-age=60"},
	{"content-language", "en"},
	{"expires", "Fri, 01 Jan 2027 00:00:00 GMT"},
	{"set-cookie", "sid=0123456789abcdef; Path=/; HttpOnly"},
	{"etag", "\"33a64df551425fcc55e4d42a148795d9\""},
	{"vary", "accept-encoding"},
	{"x-content-type-options", "nosniff"},
	{"x-frame-options", "DENY"},
	{"x-request-id", "7f9c24e8-3b1a-4c1e-9d6f-2a5b8c0d1e2f"},
	{"referrer-policy", "no-referrer"},
}

func hdr1695BenchBlock(n int, withConn bool) [][2]string {
	hs := [][2]string{{":status", "200"}, {"content-type", "application/json"}, {"content-length", "27"}}
	hs = append(hs, hdr1695BenchOthers[:n-2]...)
	if withConn {
		hs[len(hs)-1] = [2]string{"connection", "keep-alive"}
	}
	return hs
}

func BenchmarkHdr1695(b *testing.B) {
	for _, row := range []struct {
		name string
		hs   [][2]string
	}{
		{"h3", hdr1695BenchBlock(3, false)},
		{"h3-conn", hdr1695BenchBlock(3, true)},
		{"h8", hdr1695BenchBlock(8, false)},
		{"h8-conn", hdr1695BenchBlock(8, true)},
		{"h16", hdr1695BenchBlock(16, false)},
		{"h16-conn", hdr1695BenchBlock(16, true)},
		{"route13", hdr1695BenchRoute},
	} {
		b.Run(row.name, func(b *testing.B) {
			var enc h2StreamEncoder
			var block []byte
			var err error
			b.ReportAllocs()
			for b.Loop() {
				block, err = enc.encodeHeaders(row.hs)
			}
			if err != nil {
				b.Fatal(err)
			}
			b.ReportMetric(float64(len(block)), "blockB")
		})
	}
	b.Run("prefast", func(b *testing.B) {
		var out bytes.Buffer
		a := h2InlineResponseAdapter{outBuf: &out, maxFrameSize: 16384}
		s := stream.NewStream(1)
		hs := [][2]string{{"content-type", "application/json"}, {"content-length", "27"}}
		var err error
		b.ReportAllocs()
		for b.Loop() {
			out.Reset()
			err = a.WriteResponse(s, 200, hs, nil)
		}
		if err != nil {
			b.Fatal(err)
		}
		if a.enc.hpackEnc != nil {
			b.Fatal("the prefast row reached encodeHeaders")
		}
		b.ReportMetric(float64(out.Len()), "blockB")
	})
}
