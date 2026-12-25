package conn

import (
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// AsH1Stream stands for four interface assertions of Context.StreamWriter: the
// writer it names must answer two of them (Streamer, EmptyAnswerCloser) and not
// the two Context.StreamWriter then leaves out (TakeNotifier, UseStreamer). A
// writer of any other type must be asked for each.
func TestAsH1Stream(t *testing.T) {
	a := &h1ResponseAdapter{}
	s, ea, ok := AsH1Stream(a)
	if !ok || s != stream.Streamer(a) || ea != stream.EmptyAnswerCloser(a) {
		t.Fatalf("AsH1Stream(the HTTP/1 writer) = %v, %v, %v; want the writer twice and true", s, ea, ok)
	}
	if _, is := any(a).(stream.TakeNotifier); is {
		t.Error("the HTTP/1 writer is a TakeNotifier: Context.StreamWriter does not call StreamTaken on it")
	}
	if _, is := any(a).(stream.UseStreamer); is {
		t.Error("the HTTP/1 writer is a UseStreamer: Context.StreamWriter does not take its use token")
	}
	// A writer that only embeds it is another type, and takes the general way.
	if _, _, ok := AsH1Stream(&struct{ *h1ResponseAdapter }{a}); ok {
		t.Error("AsH1Stream(a wrapper of the HTTP/1 writer) = true, want false")
	}
}
