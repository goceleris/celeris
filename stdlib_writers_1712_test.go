package celeris

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#1712: the three places ToHandler copies a handler's fields to
// net/http (an answer written with the response, the same through the guard a
// StreamWriter or Detach puts in front of net/http's writer, and a streamed
// header) leave out the connection fields over HTTP/2 and copy everything over
// HTTP/1. None of the handlers of the wire tests reaches the guarded answer (a
// Blob after StreamWriter or Detach does not answer the way the other modes
// do), so this drives the writer directly.
func TestToHandlerWritersGateOnTheProtocol1712(t *testing.T) {
	fields := [][2]string{{"content-type", "text/plain"}, {"te", "gzip"}, {"keep-alive", "timeout=5"}, {"proxy-connection", "keep-alive"},
		{"upgrade", "websocket"}, {"transfer-encoding", "chunked"}, {"connection", "x-hop"}, {"x-hop", "1"}, {"x-keep", "1"}}
	for _, proto := range []uint8{1, 2} {
		for _, path := range []string{"WriteResponse", "WriteResponse guarded", "WriteHeader guarded"} {
			t.Run(fmt.Sprintf("HTTP%d/%s", proto, path), func(t *testing.T) {
				rec := httptest.NewRecorder()
				rw := &toStdlibResponseWriter{w: rec}
				s := stream.NewStream(1)
				defer s.Release()
				s.SetProtoMajor(proto)
				var err error
				switch path {
				case "WriteResponse":
					err = rw.WriteResponse(s, 200, fields, []byte("ok"))
				case "WriteResponse guarded":
					rw.escape()
					if _, ok := rw.w.(*toStdlibGuarded); !ok {
						t.Fatalf("the writer is %T, want the guard", rw.w)
					}
					err = rw.WriteResponse(s, 200, fields, []byte("ok"))
				default:
					rw.escape()
					err = rw.WriteHeader(s, 200, fields)
				}
				if err != nil {
					t.Fatal(err)
				}
				got := rec.Header()
				if proto == 1 {
					want := http.Header{}
					for _, f := range fields {
						want.Add(f[0], f[1])
					}
					for k, v := range want {
						if !slices.Equal(got[k], v) {
							t.Errorf("HTTP/1: %s = %q, want %q", k, got[k], v)
						}
					}
					return
				}
				for _, name := range []string{"Te", "Keep-Alive", "Proxy-Connection", "Upgrade", "Transfer-Encoding", "Connection", "X-Hop"} {
					if v, ok := got[name]; ok {
						t.Errorf("HTTP/2: %s = %q was copied", name, v)
					}
				}
				if got.Get("X-Keep") != "1" || got.Get("Content-Type") != "text/plain" {
					t.Errorf("HTTP/2: lost an allowed field: %v", got)
				}
			})
		}
	}
}
