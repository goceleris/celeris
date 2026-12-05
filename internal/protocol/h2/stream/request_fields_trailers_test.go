package stream

import (
	"context"
	"testing"
	"time"
)

// A request's trailers are appended to the stream's header list, after the
// request's own fields, before the handler runs. RequestFields is the list
// without them: what a handler reads as a line of the request's header.
func TestRequestFieldsStopAtTrailers(t *testing.T) {
	type seen struct{ all, own [][2]string }
	got := make(chan seen, 1)
	p := NewProcessor(HandlerFunc(func(_ context.Context, s *Stream) error {
		got <- seen{
			all: append([][2]string(nil), s.GetHeaders()...),
			own: append([][2]string(nil), s.RequestFields()...),
		}
		return nil
	}), newTestFrameWriter(), newTestResponseWriter())

	if err := p.ProcessRawHeaders(1, false, encodeHeaders(t, reqHeaders944([2]string{"x-forwarded-for", "1.2.3.4"}))); err != nil {
		t.Fatal(err)
	}
	if err := p.ProcessRawHeaders(1, true, encodeHeaders(t, [][2]string{{"x-forwarded-for", "6.6.6.6"}, {"x-sum", "1"}})); err != nil {
		t.Fatal(err)
	}
	var s seen
	select {
	case s = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler never ran")
	}
	count := func(l [][2]string, name string) (n int) {
		for _, h := range l {
			if h[0] == name {
				n++
			}
		}
		return
	}
	if n := count(s.all, "x-forwarded-for"); n != 2 {
		t.Fatalf("the full list holds %d x-forwarded-for entries, want 2 (the trailer is appended to it)", n)
	}
	if n := count(s.own, "x-forwarded-for"); n != 1 || count(s.own, "x-sum") != 0 {
		t.Fatalf("RequestFields = %q, want the request's own fields only", s.own)
	}
	if len(s.own) != 5 {
		t.Fatalf("RequestFields holds %d fields, want the 4 pseudo-headers and x-forwarded-for", len(s.own))
	}
}

func TestRequestFieldsWithoutTrailers(t *testing.T) {
	s := NewStream(1)
	t.Cleanup(s.Release)
	s.Headers = append(s.Headers, [2]string{":method", "GET"}, [2]string{"a", "1"})
	if got := s.RequestFields(); len(got) != 2 {
		t.Fatalf("RequestFields = %q, want the whole list", got)
	}
	s.MarkTrailers()
	s.AddHeadersBatch([][2]string{{"t", "2"}})
	if got := s.RequestFields(); len(got) != 2 {
		t.Fatalf("RequestFields after a trailer = %q, want 2 fields", got)
	}
	if len(s.Headers) != 3 {
		t.Fatalf("Headers = %q, want the trailer kept in the list", s.Headers)
	}
	s.MarkTrailers() // a second call keeps the first boundary
	if got := s.RequestFields(); len(got) != 2 {
		t.Fatalf("RequestFields after a second mark = %q, want 2 fields", got)
	}
	ResetH2StreamInline(s, 3)
	if s.trailerAt != 0 {
		t.Fatalf("trailerAt = %d after a reset, want 0", s.trailerAt)
	}
	s.Headers = append(s.Headers, [2]string{":method", "GET"}, [2]string{"a", "1"})
	if got := s.RequestFields(); len(got) != 2 {
		t.Fatalf("RequestFields on the reused stream = %q, want the whole list", got)
	}
}
