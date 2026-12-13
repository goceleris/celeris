package std

import (
	"net/http"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// THROWAWAY, not for merge: the go-benchmark half of the cost read of
// celeris#1713 (Refs #1712), the response write of the Std engine over HTTP/2.
// It names no symbol the change adds (not AddH2ResponseFields), so the same
// file builds on main, on the PR head and on the placement control.
//
// One row is (*stdResponseWriter).WriteResponse called directly, with no server
// and no socket: a stream of the row's protocol, a response writer that
// discards what is written (it keeps the header map, as net/http's does), the
// header map cleared before every call as BenchmarkBridgeServeHTTP does, a
// 27-byte body and the fields below. The fields are what Context.Blob hands the
// writer: content-type, content-length, then the handler's own fields. No
// pseudo-header goes to this writer (the status is an argument).
//
//	h<n>        HTTP/2, n fields: content-type, content-length and n-2 ordinary ones. No forbidden field.
//	h<n>-conn   the same with the LAST of the n replaced by "connection: keep-alive" (the restart worst case).
//	route13     HTTP/2, the 12 fields of the cluster route GET /hdr1695 (13 on the wire with :status). No forbidden field.
//	h8-h1       HTTP/1, the fields of h8: the path the change leaves as it was (a protocol test and the old loop).
//	ctl-upg     isH2CUpgrade on five request fields: code the change does not touch and nothing here calls.
//
// Metrics: fieldsN is the number of values in the writer's header map after the
// last call (what was copied), hdrB the bytes of their keys and values, proto the
// stream's protocol. They show what each arm does.

var stdh2costOthers = [][2]string{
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

// stdh2costRoute is the field list of the cluster route GET /hdr1695 as
// Context.Blob hands it to a writer (the GOBHDR95 route block without :status).
var stdh2costRoute = [][2]string{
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

func stdh2costBlock(n int, withConn bool) [][2]string {
	hs := [][2]string{{"content-type", "application/json"}, {"content-length", "27"}}
	hs = append(hs, stdh2costOthers[:n-2]...)
	if withConn {
		hs[len(hs)-1] = [2]string{"connection", "keep-alive"}
	}
	return hs
}

// stdh2costWriter is a net/http response writer that discards what it is given
// and keeps its header map, as the real one does. It is a Flusher, as the
// real one is.
type stdh2costWriter struct{ h http.Header }

func (w *stdh2costWriter) Header() http.Header         { return w.h }
func (w *stdh2costWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *stdh2costWriter) WriteHeader(int)             {}
func (w *stdh2costWriter) Flush()                      {}

func BenchmarkStdH2Cost(b *testing.B) {
	body := []byte("0123456789abcdefghijklmnopq") // 27 bytes
	for _, row := range []struct {
		name  string
		hs    [][2]string
		proto uint8
	}{
		{"h3", stdh2costBlock(3, false), 2},
		{"h3-conn", stdh2costBlock(3, true), 2},
		{"h8", stdh2costBlock(8, false), 2},
		{"h8-conn", stdh2costBlock(8, true), 2},
		{"h16", stdh2costBlock(16, false), 2},
		{"h16-conn", stdh2costBlock(16, true), 2},
		{"route13", stdh2costRoute, 2},
		{"h8-h1", stdh2costBlock(8, false), 1},
	} {
		b.Run(row.name, func(b *testing.B) {
			w := &stdh2costWriter{h: http.Header{}}
			rw := &stdResponseWriter{w: w}
			s := stream.NewStream(1)
			s.SetProtoMajor(row.proto)
			var err error
			b.ReportAllocs()
			for b.Loop() {
				clear(w.h)
				err = rw.WriteResponse(s, 200, row.hs, body)
			}
			if err != nil {
				b.Fatal(err)
			}
			n, bytes := 0, 0
			for k, vs := range w.h {
				for _, v := range vs {
					n++
					bytes += len(k) + len(v)
				}
			}
			b.ReportMetric(float64(n), "fieldsN")
			b.ReportMetric(float64(bytes), "hdrB")
			b.ReportMetric(float64(s.ProtoMajor()), "proto")
		})
	}
	b.Run("ctl-upg", func(b *testing.B) {
		h := http.Header{"Accept": {"*/*"}, "User-Agent": {"x"}, "Host": {"h"}, "Connection": {"keep-alive"}, "Accept-Encoding": {"gzip"}}
		up := false
		b.ReportAllocs()
		for b.Loop() {
			up = isH2CUpgrade(h)
		}
		if up {
			b.Fatal("an ordinary request read as an upgrade")
		}
		b.ReportMetric(float64(len(h)), "fieldsN")
		b.ReportMetric(0, "hdrB")
		b.ReportMetric(0, "proto")
	})
}
