package conn

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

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

// TestH1ServerCloseVerdict1695 pins which closes are the server's
// (EndedByServer, errServerClose: the engines linger on them) and which are
// not (the client's own close, a stream the handler cut short). Every close is
// still an errConnectionClose for errors.Is.
func TestH1ServerCloseVerdict1695(t *testing.T) {
	respond := func(hdrs ...[2]string) funcHandler884 {
		return func(_ context.Context, s *stream.Stream) error {
			return s.ResponseWriter.WriteResponse(s, 200, append([][2]string{{"content-type", "text/plain"}}, hdrs...), []byte("ok"))
		}
	}
	closeHdr := [2]string{"connection", "close"}
	streamed := funcHandler884(func(_ context.Context, s *stream.Stream) error {
		if err := s.ResponseWriter.(stream.Streamer).WriteHeader(s, 200, [][2]string{{"connection", "close"}}); err != nil {
			return err
		}
		return nil // ended by handleH1Request with the last chunk
	})
	cut := funcHandler884(func(_ context.Context, s *stream.Stream) error {
		// Declares 10 bytes and sends none: the response is cut, the conn closed.
		return s.ResponseWriter.(stream.Streamer).WriteHeader(s, 200, [][2]string{{"content-length", "10"}})
	})
	failing := funcHandler884(func(context.Context, *stream.Stream) error { return errors.New("boom") })
	failingStream := funcHandler884(func(_ context.Context, s *stream.Stream) error {
		if err := s.ResponseWriter.(stream.Streamer).WriteHeader(s, 200, [][2]string{{"content-length", "10"}}); err != nil {
			return err
		}
		return errors.New("boom mid-stream")
	})

	for _, tc := range []struct {
		name     string
		h        stream.Handler
		req      string
		setup    func(*H1State)
		server   bool // EndedByServer, and IsServerClose for a close verdict
		closeErr bool // errors.Is(err, errConnectionClose)
	}{
		{"handler close", respond(closeHdr), "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", nil, true, true},
		{"handler close, streamed", streamed, "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", nil, true, true},
		{"shutdown flag", respond(), "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", func(s *H1State) {
			var f atomic.Bool
			f.Store(true)
			s.Shutdown = &f
		}, true, true},
		{"close after (gate)", respond(), "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", func(s *H1State) { s.CloseAfter = true }, true, true},
		{"client close", respond(), "GET /x HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n", nil, false, true},
		{"client close and handler close", respond(closeHdr), "GET /x HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n", nil, false, true},
		{"HTTP/1.0", respond(), "GET /x HTTP/1.0\r\nHost: a\r\n\r\n", nil, false, true},
		{"stream cut", cut, "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", nil, false, true},
		{"handler error mid-stream after close after", failingStream, "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", func(s *H1State) { s.CloseAfter = true }, false, false},
		{"stream cut after close after", cut, "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", func(s *H1State) { s.CloseAfter = true }, false, true},
		{"500 after a handler error", failing, "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", nil, true, false},
		{"400", respond(), "GET /x HTTP/1.1\r\nHost: a\r\nContent-Length: zz\r\n\r\n", nil, true, false},
		{"413", respond(), "POST /x HTTP/1.1\r\nHost: a\r\nContent-Length: 100\r\n\r\n", func(s *H1State) { s.MaxRequestBodySize = 10 }, true, false},
		{"keep-alive", respond(), "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", nil, false, false},
		// io_uring's fixed-file mode (celeris#1699): a handler's close keeps the
		// connection; the shutdown still ends it, as the server's close.
		{"handler close, fixed-file mode", respond(closeHdr), "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", func(s *H1State) { s.HandlerCloseStays = true }, false, false},
		{"shutdown, fixed-file mode", respond(closeHdr), "GET /x HTTP/1.1\r\nHost: a\r\n\r\n", func(s *H1State) {
			s.HandlerCloseStays = true
			var f atomic.Bool
			f.Store(true)
			s.Shutdown = &f
		}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := NewH1State()
			if tc.setup != nil {
				tc.setup(st)
			}
			var k sink884
			err := process884(st, tc.h, &k, tc.req)
			if got := errors.Is(err, errConnectionClose); got != tc.closeErr {
				t.Errorf("err %v: errors.Is(errConnectionClose) = %v, want %v", err, got, tc.closeErr)
			}
			if (tc.name == "keep-alive" || tc.name == "handler close, fixed-file mode") && err != nil {
				t.Errorf("err %v, want nil", err)
			}
			if got := st.EndedByServer(); got != tc.server {
				t.Errorf("EndedByServer() = %v, want %v (err %v, out %q)", got, tc.server, err, k.buf.String())
			}
			if tc.closeErr {
				if got := IsServerClose(err); got != tc.server {
					t.Errorf("IsServerClose(%v) = %v, want %v", err, got, tc.server)
				}
			}
			CloseH1(st)
			if st.EndedByServer() {
				t.Error("CloseH1 left EndedByServer set")
			}
		})
	}
}

// TestH1HandlerCloseStaysInFixedFileMode1695: with HandlerCloseStays (io_uring's
// fixed-file mode, celeris#1699) a handler's Connection: close is sent as the
// handler wrote it and does not end the connection, on every head builder.
func TestH1HandlerCloseStaysInFixedFileMode1695(t *testing.T) {
	headers := [][2]string{{"content-type", "text/x"}, {"Connection", "close"}}
	for name, write := range map[string]func(*h1ResponseAdapter) []byte{
		"WriteResponse": func(a *h1ResponseAdapter) []byte {
			var out []byte
			a.write = func(b []byte) { out = append(out, b...) }
			_ = a.WriteResponse(nil, 200, headers, []byte("hello"))
			return out
		},
		"WriteHeader": func(a *h1ResponseAdapter) []byte {
			var out []byte
			a.write = func(b []byte) { out = append(out, b...) }
			_ = a.WriteHeader(nil, 200, headers)
			return out
		},
		"appendFileResponseHead": func(a *h1ResponseAdapter) []byte {
			return a.appendFileResponseHead(nil, 200, headers, 5)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := &h1ResponseAdapter{keepAlive: true, handlerCloseStays: true}
			out := string(write(a))
			if !a.keepAlive {
				t.Errorf("keepAlive cleared: the handler's close ended the connection")
			}
			head, _, _ := strings.Cut(out, "\r\n\r\n")
			if !strings.Contains(strings.ToLower(head), "\r\nconnection: close") {
				t.Errorf("the handler's Connection header is not sent: %q", head)
			}
		})
	}
}
