package celeris

import (
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// The cost of Context.Copy (celeris#1575), on HTTP/1 Contexts of three shapes:
// 3 headers and no params; 10 typical headers and 2 params; the same plus 3
// stored values (a pointer, an int and a struct pointer, which are shared), or
// plus 3 stored strings (which are copied, one allocation each). Run without
// -race.
func BenchmarkCopy1575(b *testing.B) {
	three := [][2]string{
		{"host", "api.example.com"},
		{"user-agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36"},
		{"accept", "*/*"},
	}
	ten := append(append([][2]string{}, three...),
		[2]string{"accept-encoding", "gzip, deflate, br"},
		[2]string{"accept-language", "en-US,en;q=0.9"},
		[2]string{"authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.abc"},
		[2]string{"content-type", "application/json"},
		[2]string{"cookie", "sid=0123456789abcdef; theme=dark"},
		[2]string{"x-request-id", "7b0c3f2e-9d1a-4c55-b1f6-2a7e9c0d4b11"},
		[2]string{"x-forwarded-for", "203.0.113.7"},
	)
	type user struct{ id int }
	cases := []struct {
		name    string
		headers [][2]string
		params  int
		keys    func(c *Context)
	}{
		{"3headers", three, 0, nil},
		{"10headers_2params", ten, 2, nil},
		{"10headers_2params_3keys", ten, 2, func(c *Context) {
			c.Set("user", &user{1})
			c.Set("n", 7)
			c.Set("claims", &struct{ sub string }{"123"})
		}},
		{"10headers_2params_3stringkeys", ten, 2, func(c *Context) {
			c.Set("role", "admin")
			c.SetString("tenant", "acme")
			c.SetRequestID("7b0c3f2e")
		}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			s := stream.NewH1Stream(1)
			s.Method, s.Path = "GET", "/v1/orgs/acme/users/42?expand=roles"
			s.RemoteAddr = "198.51.100.4:51234"
			s.Headers = tc.headers
			s.ResponseWriter = &mockResponseWriter{}
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)
			if tc.params > 0 {
				addTestParam(c, "org", "acme")
				addTestParam(c, "id", "42")
			}
			if tc.keys != nil {
				tc.keys(c)
			}
			var sink *RequestCopy
			b.ReportAllocs()
			for b.Loop() {
				sink = c.Copy()
			}
			if sink.Method() != "GET" {
				b.Fatal(sink.Method())
			}
		})
	}
}
