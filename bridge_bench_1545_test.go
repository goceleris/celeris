package celeris

import (
	"net/http"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// The cost of the request Adapt builds (celeris#1545): allocations and bytes
// per adapted request, with a peer address on the stream. The request sets
// r.RemoteAddr from the connection's own address string, which is not copied.

type nopResponseWriter1545 struct{}

func (nopResponseWriter1545) WriteResponse(*stream.Stream, int, [][2]string, []byte) error {
	return nil
}

func benchAdapt1545(b *testing.B, method string, body []byte) {
	adapted := Adapt(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	s := stream.NewStream(1)
	s.ResponseWriter = nopResponseWriter1545{}
	s.Headers = [][2]string{
		{":method", method},
		{":path", "/api/items/42"},
		{":scheme", "http"},
		{":authority", "api.example.com"},
		{"user-agent", "bench/1.0"},
		{"accept", "application/json"},
		{"authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.e30.ZRrHA1JJJW8opsbCGfG_HACGpVUMN_a9IV7pAx_Zmeo"},
		{"x-request-id", "0f8c2a3e-6b1d-4c9e-9a57-3d2e1f0b7c64"},
	}
	s.RemoteAddr = "192.0.2.7:51234"
	if body != nil {
		s.SetRawBody(body)
	}
	handlers := []HandlerFunc{adapted}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c := acquireContext(s)
		c.handlers = handlers
		if err := c.Next(); err != nil {
			b.Fatal(err)
		}
		releaseContext(c)
	}
}

func BenchmarkAdaptRequest1545GET(b *testing.B) { benchAdapt1545(b, "GET", nil) }

func BenchmarkAdaptRequest1545POST(b *testing.B) {
	benchAdapt1545(b, "POST", []byte(`{"name":"widget","qty":3}`))
}
