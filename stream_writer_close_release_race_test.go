package celeris

import (
	"errors"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// closeInRelease is a streamer whose wire Close is still under way when the
// request is released: it reports that it was entered and returns, with nil,
// only after the release has begun.
type closeInRelease struct {
	recordingStreamer835
	entered  chan struct{}
	released chan struct{}
}

func (s *closeInRelease) Close(*stream.Stream) error {
	close(s.entered)
	<-s.released
	// Long enough for the release to finish. Nothing here orders the release's
	// writes before what Close reads next, which is what -race is asked about.
	time.Sleep(time.Millisecond)
	return nil
}

// A handler returns without Detach while another goroutine of its is inside
// StreamWriter.Close: documented misuse, which must stay harmless. The release
// writes Context.streamWriter while that Close reads it, to decide which writers
// to close. TestDetachMisuseStd's h2c/concurrent row meets this rarely; here the
// wire Close forces it, so a -race run sees the pair every time (once per
// process). The release is signalled from an OnRelease hook, which runs before
// the writes: a signal sent after releaseContext had returned would order them
// before Close's read, and -race would have nothing to report. The test also
// holds what the writers answer afterwards.
func TestStreamWriterCloseStillRunningAtRelease(t *testing.T) {
	for _, tc := range []struct {
		name  string
		takes int // writers taken; the first one is closed
	}{
		{"one writer", 1},    // Close's own read
		{"two writers", 2},   // and the path through closeWriters
		{"three writers", 3}, // with a chain below the head
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			t.Cleanup(s.Release)
			rec := &closeInRelease{entered: make(chan struct{}), released: make(chan struct{})}
			s.ResponseWriter = rec
			c := acquireContext(s)
			c.OnRelease(func() { close(rec.released) }) // runs first in the release
			writers := make([]*StreamWriter, tc.takes)
			for i := range writers {
				writers[i] = c.StreamWriter()
			}
			sw := writers[0]
			if _, err := sw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- sw.Close() }()
			<-rec.entered
			releaseContext(c)
			if err := <-done; err != nil {
				t.Fatalf("the Close under way at the release = %v, want nil", err)
			}
			// The request has ended: the late Close must not have turned its
			// writers back into closed ones, which would answer a Write with nil.
			for i, w := range writers {
				if n, err := w.Write([]byte("x")); n != 0 || !errors.Is(err, ErrStreamEnded) {
					t.Errorf("writer %d after the release: Write = (%d, %v), want (0, ErrStreamEnded)", i+1, n, err)
				}
			}
		})
	}
}
