package celeris

import (
	"net/http"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

type nopHeadersWriter struct{}

func (nopHeadersWriter) WriteResponse(*stream.Stream, int, [][2]string, []byte) error { return nil }

// benchAdaptHeaders runs one adapted request per iteration after a middleware
// set the headers in before; the handler is h.
func benchAdaptHeaders(b *testing.B, before [][2]string, h http.HandlerFunc) {
	s, _ := newTestStream("GET", "/h")
	s.ResponseWriter = nopHeadersWriter{}
	defer s.Release()
	adapted := AdaptFunc(h)
	b.ReportAllocs()
	for b.Loop() {
		c := acquireContext(s)
		for _, kv := range before {
			c.AddHeader(kv[0], kv[1])
		}
		_ = adapted(c)
		releaseContext(c)
	}
}

var benchBeforeCORS = [][2]string{
	{"access-control-allow-origin", "https://a.example"},
	{"vary", "Origin"},
	{"x-request-id", "0f8c2a3e"},
	{"x-content-type-options", "nosniff"},
}

// The handler sets only its Content-Type: the copy loop has nothing else to do.
func BenchmarkAdaptHeadersNone(b *testing.B) {
	benchAdaptHeaders(b, benchBeforeCORS, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
}

// The handler sets three headers, one of which a middleware set already.
func BenchmarkAdaptHeadersSetThree(b *testing.B) {
	benchAdaptHeaders(b, benchBeforeCORS, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://b.example")
		w.Header().Set("X-Handler", "1")
		w.Header().Add("Set-Cookie", "pref=dark")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
}

// The handler sets three headers no middleware set: no replace happens.
func BenchmarkAdaptHeadersSetThreeFresh(b *testing.B) {
	benchAdaptHeaders(b, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-A", "1")
		w.Header().Set("X-B", "2")
		w.Header().Set("X-C", "3")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
}

// The handler sets no Content-Type: the body's type is detected from its first
// bytes, as net/http does. The cost is paid only by handlers that set none.
func BenchmarkAdaptHeadersNoType(b *testing.B) {
	benchAdaptHeaders(b, benchBeforeCORS, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
}
