package celeris

import (
	"errors"
	"slices"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#1770: done called, with the handler returned, while a Close is
// running, and the Close then fails.
// done finds the writer claimed by the Close and leaves it; the Close, giving
// the claim up, must not leave the writer open: from done on every Write, Flush
// and WriteHeader answers ErrStreamEnded and reaches no engine. (Where done
// ends the response: the native HTTP/1 writer, a stream.DoneCompleter.)

type doneDuringClose1770 struct {
	closer1766
	during func()
}

func (d *doneDuringClose1770) Close(s *stream.Stream) error {
	if during := d.during; during != nil {
		d.during = nil
		during()
	}
	return d.closer1766.Close(s)
}

func (d *doneDuringClose1770) CompleteDetached(*stream.Stream, bool) bool { return true }

var _ stream.DoneCompleter = (*doneDuringClose1770)(nil)

func TestFailedCloseDoesNotReopenAfterDone1770(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	t.Cleanup(s.Release)
	rec := &doneDuringClose1770{}
	s.ResponseWriter = rec
	c := acquireContext(s)
	done := c.Detach()
	sw := c.StreamWriter()
	if _, err := sw.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("the close failed")
	rec.during, rec.closeErr = func() { c.handlerReturned(); done() }, boom
	if err := sw.Close(); !errors.Is(err, boom) {
		t.Fatalf("Close = %v, want the engine's error", err)
	}
	sent := slices.Clone(rec.streamed)
	if n, err := sw.Write([]byte("late")); n != 0 || !errors.Is(err, ErrStreamEnded) {
		t.Errorf("Write after done = (%d, %v), want (0, ErrStreamEnded)", n, err)
	}
	if err := sw.Flush(); !errors.Is(err, ErrStreamEnded) {
		t.Errorf("Flush after done = %v, want ErrStreamEnded", err)
	}
	if err := sw.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
		t.Errorf("WriteHeader after done = %v, want ErrStreamEnded", err)
	}
	if !slices.Equal(rec.streamed, sent) {
		t.Errorf("the engine saw %v after done, want %v", rec.streamed, sent)
	}
}
