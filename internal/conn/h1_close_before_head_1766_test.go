package conn

import (
	"strings"
	"testing"
)

// celeris#1766: a Close before any WriteHeader on an HTTP/1 response writes the
// empty 200 that a handler which sends nothing gets, whole and at once, and the
// response is over: a second Close, a Write and a Flush stage nothing, and the
// connection is not left with a bare last chunk (which a client reads as the
// start of the next response).
func TestH1CloseBeforeHead1766(t *testing.T) {
	for _, tc := range []struct {
		name string
		head bool
	}{{"GET", false}, {"HEAD", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var out []byte
			a := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: true, isHEAD: tc.head}
			if err := a.Close(nil); err != nil {
				t.Fatalf("Close: %v", err)
			}
			got := string(out)
			if !strings.HasPrefix(got, "HTTP/1.1 200 OK\r\n") || !strings.HasSuffix(got, "\r\n\r\n") ||
				!strings.Contains(got, "content-length: 0\r\n") || strings.Contains(strings.ToLower(got), "transfer-encoding") ||
				strings.Count(got, "\r\n\r\n") != 1 {
				t.Fatalf("Close before WriteHeader staged %q, want one empty 200 head with content-length: 0", got)
			}
			if !a.streamBegun || a.streamOpen {
				t.Fatalf("after Close streamBegun=%v streamOpen=%v, want a begun response that is over", a.streamBegun, a.streamOpen)
			}
			n := len(out)
			if err := a.Close(nil); err != nil {
				t.Fatalf("second Close: %v", err)
			}
			if err := a.Write(nil, []byte("late")); err != nil {
				t.Fatalf("Write after Close: %v", err)
			}
			if err := a.Flush(nil); err != nil {
				t.Fatalf("Flush after Close: %v", err)
			}
			if len(out) != n {
				t.Fatalf("a second Close, a Write and a Flush staged %q more", out[n:])
			}
		})
	}
}

// With the connection closing (keepAlive false) the empty answer carries
// Connection: close, as every head of such a response does.
func TestH1CloseBeforeHeadClosing1766(t *testing.T) {
	var out []byte
	a := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: false}
	if err := a.Close(nil); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !strings.Contains(string(out), "connection: close\r\n") {
		t.Fatalf("staged %q, want a connection: close line", out)
	}
}
