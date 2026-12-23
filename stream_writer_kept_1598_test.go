package celeris

// celeris#1598: a StreamWriter kept by a goroutine past its handler (no Detach)
// is refused from the Context's release on: every call returns
// stream.ErrStreamEnded and reaches nothing. On HTTP/1 the writer's streamer is
// the connection's response adapter, which the next request reuses, so a call
// that got through wrote into the next response. The engine tests
// (stream_writer_kept_1598_linux_test.go) show it on the wire; these show every
// entry of the writer.

import (
	"context"
	"errors"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// keptWriterCalls makes every call a kept StreamWriter can make and returns
// what each returned, by name.
func keptWriterCalls(sw *StreamWriter) map[string]error {
	out := map[string]error{}
	out["WriteHeader"] = sw.WriteHeader(200, [][2]string{{"x-late", "1"}})
	_, out["Write"] = sw.Write([]byte("@@LATE@@"))
	out["Flush"] = sw.Flush()
	out["Close"] = sw.Close()
	return out
}

func newKeptStream(rec *recordingStreamer835) *stream.Stream {
	s := stream.NewH1Stream(1)
	s.Method, s.Path = "GET", "/r"
	s.ResponseWriter = rec
	return s
}

func TestKeptStreamWriterIsRefusedAfterRelease1598(t *testing.T) {
	rec := &recordingStreamer835{}
	s := newKeptStream(rec)
	defer s.Release()
	c := acquireContext(s)
	// Two writers on one request: the first is kept by a goroutine, the
	// handler answers through the second.
	sw1 := c.StreamWriter()
	sw2 := c.StreamWriter()
	if sw1 == nil || sw2 == nil || sw1 == sw2 {
		t.Fatalf("writers %p %p", sw1, sw2)
	}
	if err := sw2.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sw2.Write([]byte("r1-body")); err != nil {
		t.Fatal(err)
	}
	if err := sw2.Close(); err != nil {
		t.Fatal(err)
	}
	sent := len(rec.streamed)
	releaseContext(c)

	for name, sw := range map[string]*StreamWriter{"first writer": sw1, "second writer": sw2} {
		before := sw.BytesWritten()
		for call, err := range keptWriterCalls(sw) {
			if !errors.Is(err, stream.ErrStreamEnded) {
				t.Errorf("%s, %s after the release: %v, want ErrStreamEnded", name, call, err)
			}
		}
		if sw.BytesWritten() != before {
			t.Errorf("%s: BytesWritten moved from %d to %d", name, before, sw.BytesWritten())
		}
	}
	if len(rec.streamed) != sent {
		t.Fatalf("a kept writer reached the stream: %v", rec.streamed[sent:])
	}

	// The next request on the connection has a writer of its own that works.
	c2 := acquireContext(s)
	sw := c2.StreamWriter()
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatalf("the next request's writer: %v", err)
	}
	if _, err := sw1.Write([]byte("@@LATE@@")); !errors.Is(err, stream.ErrStreamEnded) {
		t.Fatalf("the kept writer while the next request streams: %v", err)
	}
	releaseContext(c2)
}

// A writer given back by reclaimUnusedStreamWriter (the handler failed before
// sending anything, celeris#835) is refused too: the error path answers the
// request, and a goroutine that kept the writer must not send a second
// response behind that answer.
func TestReclaimedStreamWriterIsRefused1598(t *testing.T) {
	rec := &recordingStreamer835{}
	s := newKeptStream(rec)
	defer s.Release()
	c := acquireContext(s)
	sw := c.StreamWriter()
	if !c.reclaimUnusedStreamWriter() {
		t.Fatal("an unused writer was not reclaimed")
	}
	for call, err := range keptWriterCalls(sw) {
		if !errors.Is(err, stream.ErrStreamEnded) {
			t.Errorf("%s on a reclaimed writer: %v, want ErrStreamEnded", call, err)
		}
	}
	if len(rec.streamed) != 0 {
		t.Fatalf("a reclaimed writer reached the stream: %v", rec.streamed)
	}
	releaseContext(c)
}

// A writer that a before-send function refused keeps that refusal after the
// release: the end of the request does not replace its error.
func TestBeforeSendRefusalOutlivesTheRelease1598(t *testing.T) {
	boom := errors.New("store down")
	rec := &recordingStreamer835{}
	s := newKeptStream(rec)
	defer s.Release()
	c := acquireContext(s)
	f := func() error { return boom }
	c.setBeforeSend(&f)
	sw := c.StreamWriter()
	if err := sw.WriteHeader(200, nil); !errors.Is(err, boom) {
		t.Fatalf("first use: %v", err)
	}
	releaseContext(c)
	if _, err := sw.Write([]byte("x")); !errors.Is(err, boom) {
		t.Fatalf("after the release: %v, want the before-send refusal", err)
	}
}

// The refusal does not depend on the writer's kind: a plain streamer (HTTP/1,
// std) and one that presents the stream's use token (HTTP/2) are both refused
// at the release, before the token is even asked.
func TestKeptStreamWriterRefusedOnEveryWriterKind1598(t *testing.T) {
	for _, rw := range []interface {
		stream.ResponseWriter
		stream.Streamer
	}{&recordingStreamer835{}, &useStreamer{}} {
		s := stream.NewStream(1)
		s.Headers = [][2]string{{":method", "GET"}, {":path", "/"}}
		s.ResponseWriter = rw
		c := acquireContext(s)
		sw := c.StreamWriter()
		if sw == nil {
			t.Fatalf("%T: nil writer", rw)
		}
		releaseContext(c)
		for call, err := range keptWriterCalls(sw) {
			if !errors.Is(err, stream.ErrStreamEnded) {
				t.Errorf("%T, %s after the release: %v", rw, call, err)
			}
		}
		s.Release()
	}
}

// drainWriter1598 is a streamer that reports an unsent count and waits in
// WaitDrain, as the native engines' adapters do, and counts the calls that
// reach it.
type drainWriter1598 struct {
	*recordingStreamer835
	unsent   int
	unsentN  int
	waitedN  int
	waitDone error
}

func (d *drainWriter1598) UnsentUse(*stream.Stream, uint64) int {
	d.unsentN++
	return d.unsent
}

func (d *drainWriter1598) WaitDrainUse(context.Context, *stream.Stream, uint64, int) error {
	d.waitedN++
	return d.waitDone
}

var errWaited1598 = errors.New("waited on the connection")

// Unsent and WaitDrain (celeris#1542) of a writer kept past the release: no
// unsent count, and the refusal at once, without waiting on the connection.
// The writer reports a count and waits while its request runs, so a pass after
// the release is the refusal's doing and not the stand-in of a writer that
// cannot report one.
func TestKeptStreamWriterUnsentAndWaitDrain1598(t *testing.T) {
	dw := &drainWriter1598{recordingStreamer835: &recordingStreamer835{}, unsent: 4096, waitDone: errWaited1598}
	s := newKeptStream(dw.recordingStreamer835)
	s.ResponseWriter = dw
	defer s.Release()
	c := acquireContext(s)
	sw := c.StreamWriter()
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	// While the request runs the writer reaches the streamer.
	if u := sw.Unsent(); u != 4096 {
		t.Fatalf("Unsent while the request runs = %d, want 4096: the writer does not report the streamer's count, so the check below pins nothing", u)
	}
	if err := sw.WaitDrain(context.Background(), 0); !errors.Is(err, errWaited1598) {
		t.Fatalf("WaitDrain while the request runs = %v, want the streamer's error: the writer does not wait on the streamer", err)
	}
	releaseContext(c)
	unsentN, waitedN := dw.unsentN, dw.waitedN
	if u := sw.Unsent(); u != 0 {
		t.Errorf("Unsent after the release = %d, want 0", u)
	}
	if err := sw.WaitDrain(context.Background(), 0); !errors.Is(err, stream.ErrStreamEnded) {
		t.Errorf("WaitDrain after the release = %v, want ErrStreamEnded", err)
	}
	if dw.unsentN != unsentN || dw.waitedN != waitedN {
		t.Errorf("after the release Unsent reached the streamer %d times and WaitDrain %d times, want 0 and 0",
			dw.unsentN-unsentN, dw.waitedN-waitedN)
	}
}
