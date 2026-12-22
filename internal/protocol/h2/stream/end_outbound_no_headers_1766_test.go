package stream

import (
	"errors"
	"testing"
)

// celeris#1766: EndOutbound on a stream whose HEADERS were never sent (a Close
// before any WriteHeader) sends nothing, marks nothing and returns nil: the
// processor answers the stream at the handler's return. It must not put an
// END_STREAM on the wire before a head. A stream with HEADERS out is ended as
// before, and one whose use is over still reports it.
func TestEndOutboundBeforeHeaders1766(t *testing.T) {
	m := NewManager()
	s := m.CreateStream(1)
	s.SetState(StateOpen)
	send, rec := recorder904()
	gen := s.Gen()

	if err := m.EndOutbound(s, gen, send); err != nil {
		t.Fatalf("EndOutbound before the headers: %v, want nil", err)
	}
	if rec.call != 0 || rec.end {
		t.Fatalf("EndOutbound before the headers sent %d times (END_STREAM %v), want nothing", rec.call, rec.end)
	}
	if s.flags.Load()&flagRespEnded != 0 {
		t.Fatal("EndOutbound before the headers marked the response ended")
	}
	if err := m.EndOutbound(s, gen, send); err != nil || rec.call != 0 {
		t.Fatalf("a second EndOutbound before the headers: %v, %d sends, want nil and none", err, rec.call)
	}

	s.SetHeadersSent()
	if err := m.EndOutbound(s, gen, send); err != nil || rec.call != 1 || !rec.end {
		t.Fatalf("EndOutbound after the headers: %v, %d sends, END_STREAM %v, want nil, one send with END_STREAM", err, rec.call, rec.end)
	}

	// A use that is over still answers ErrStreamEnded, headers or not.
	m2 := NewManager()
	s2 := m2.CreateStream(1)
	s2.SetState(StateOpen)
	gen2 := s2.Gen()
	s2.EndUse()
	send2, rec2 := recorder904()
	if err := m2.EndOutbound(s2, gen2, send2); !errors.Is(err, ErrStreamEnded) || rec2.call != 0 {
		t.Fatalf("EndOutbound on an ended use with no headers: %v, %d sends, want ErrStreamEnded and none", err, rec2.call)
	}
}
